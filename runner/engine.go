package runner

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/air-verse/air/internal/filenotify"
	"github.com/fsnotify/fsnotify"
	"github.com/joho/godotenv"
)

type buildEvent struct {
	filename   string
	discovered bool
}

// Engine ...
type Engine struct {
	config *Config

	exiter    exiter
	proxy     *Proxy
	logger    *logger
	watcher   filenotify.FileWatcher
	debugMode bool
	runArgs   []string
	running   atomic.Bool

	eventCh       chan buildEvent
	ruleEventChs  []chan string
	watcherStopCh chan bool
	// buildMu lets one buildRun run at a time, so two builds never both stop and start the bin.
	buildMu sync.Mutex
	// buildStopCh belongs to the newest build; start closes it to supersede that build. Each build
	// has its own channel, so a stop signal never reaches a newer build (issue #784).
	buildStopCh chan struct{}
	// binStopCh is a channel for process termination control
	// Type chan<- chan int indicates it's a send-only channel that transmits another channel(chan int)
	binStopCh chan<- chan int
	exitCh    chan bool
	// rerunStopCh belongs to the newest runBin. stopBin closes it, so that a bin waiting for
	// rerun_delay is not started again.
	rerunStopCh chan struct{}

	mu            sync.RWMutex
	watchers      uint
	fileChecksums *checksumMap
	// ownWatchRuleFiles holds the rule include_file paths that are watched as single files, because
	// their directory is not watched. They have to be rewatched after an atomic editor save.
	ownWatchRuleFiles sync.Map
	// watchedPaths holds every path that has a watch, and knownFiles the files in them that can
	// start a build or a rule, so that the files can be queued when their directory goes away.
	watchedPaths sync.Map
	knownFiles   sync.Map

	ll sync.Mutex // lock for logger

	// globalEnv stores the original env values before air modified them
	// key:original value (empty string means it was unset)
	globalEnv map[string]*string
	// loadedEnv tracks env values that were set by the last env file load
	loadedEnv map[string]string
}

// NewEngineWithConfig ...
func NewEngineWithConfig(cfg *Config, debugMode bool) (*Engine, error) {
	logger := newLogger(cfg)
	watcher, err := newWatcher(cfg)
	if err != nil {
		return nil, err
	}
	var entryArgs []string
	if len(cfg.Build.FullBin) == 0 {
		entryArgs = cfg.Build.Entrypoint.args()
	}
	runArgs := make([]string, 0, len(entryArgs)+len(cfg.Build.ArgsBin))
	if len(entryArgs) > 0 {
		runArgs = append(runArgs, entryArgs...)
	}
	runArgs = append(runArgs, cfg.Build.ArgsBin...)
	ruleEventChs := make([]chan string, len(cfg.Build.Rules))
	for i := range ruleEventChs {
		ruleEventChs[i] = make(chan string, 100)
	}
	e := Engine{
		config:        cfg,
		exiter:        defaultExiter{},
		proxy:         NewProxy(&cfg.Proxy),
		logger:        logger,
		watcher:       watcher,
		debugMode:     debugMode,
		runArgs:       runArgs,
		eventCh:       make(chan buildEvent, 1000),
		ruleEventChs:  ruleEventChs,
		watcherStopCh: make(chan bool, 10),
		exitCh:        make(chan bool),
		fileChecksums: &checksumMap{m: make(map[string]string)},
		watchers:      0,
		globalEnv:     map[string]*string{},
	}

	return &e, nil
}

// NewEngine ...
func NewEngine(cfgPath string, args map[string]TomlInfo, debugMode bool) (*Engine, error) {
	var err error
	cfg, err := InitConfig(cfgPath, args)
	if err != nil {
		return nil, err
	}
	return NewEngineWithConfig(cfg, debugMode)
}

// Run run run
func (e *Engine) Run() {
	if len(os.Args) > 1 && os.Args[1] == "init" {
		configName, err := writeDefaultConfig()
		if err != nil {
			log.Fatalf("Failed writing default config: %+v", err) //nolint:forbidigo // Run is exported without an error result
		}
		fmt.Printf("%s file created to the current directory with the default settings\n", configName)
		return
	}

	e.mainDebug("CWD: %s", e.config.Root)

	var err error
	if err = e.checkRunEnv(); err != nil {
		os.Exit(1) //nolint:forbidigo // Run is exported without an error result; the app has not started yet
	}
	if err = e.watchConfiguredDirs(); err != nil {
		os.Exit(1) //nolint:forbidigo // Run is exported without an error result; the app has not started yet
	}

	e.start()
	e.cleanup()
}

func (e *Engine) checkRunEnv() error {
	p := e.config.tmpPath()
	if _, err := os.Stat(p); os.IsNotExist(err) {
		e.runnerLog("mkdir %s", p)
		if err := os.MkdirAll(p, 0o755); err != nil {
			e.runnerLog("failed to mkdir, error: %s", err.Error())
			return err
		}
	}
	return nil
}

func (e *Engine) watchConfiguredDirs() error {
	type watchTarget struct {
		path     string
		optional bool
	}
	targets := []watchTarget{{path: e.config.Root, optional: false}}
	for _, dir := range e.config.Build.extraIncludeDirs {
		targets = append(targets, watchTarget{path: dir, optional: true})
	}
	for _, rule := range e.config.Build.Rules {
		for _, dir := range rule.includeDirAbs {
			targets = append(targets, watchTarget{path: dir, optional: true})
		}
	}

	seen := make(map[string]struct{}, len(targets))
	// Startup walks and their concurrent checksum scans share one set of watches.
	registered := &watchSet{}
	for _, target := range targets {
		if target.path == "" {
			continue
		}
		cleaned := filepath.Clean(target.path)
		if _, ok := seen[cleaned]; ok {
			continue
		}
		if _, err := os.Stat(cleaned); err != nil {
			if os.IsNotExist(err) && target.optional {
				e.watcherLog("include_dir %s does not exist, skipping", e.config.rel(cleaned))
				continue
			}
			// Run exits on this error without printing it.
			e.mainLog("failed to watch %s, error: %s", cleaned, err.Error())
			return err
		}
		if err := e.watchTreeUnique(cleaned, nil, registered); err != nil {
			return err
		}
		seen[cleaned] = struct{}{}
	}
	// The walks skip directories left out by include_dir, exclude_dir or a leading dot,
	// but an include_file there still has to be watched, for the main build and for rules.
	files := make([]string, 0, len(e.config.Build.IncludeFile))
	for _, file := range e.config.Build.IncludeFile {
		files = append(files, filepath.Join(e.config.Root, file))
	}
	for i := range e.config.Build.Rules {
		rule := &e.config.Build.Rules[i]
		for _, file := range rule.IncludeFile {
			path := filepath.Join(e.config.Root, file)
			// A watched directory already reports the file.
			if _, ok := registered.Load(filepath.Dir(path)); ok || !e.ruleMatches(rule, path) {
				continue
			}
			e.ownWatchRuleFiles.Store(path, struct{}{})
			files = append(files, path)
		}
	}
	for _, path := range files {
		if _, ok := registered.Load(path); ok {
			continue
		}
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		// watchPath logs the error. One unreadable file must not keep air from starting.
		_ = e.watchPath(path, registered)
	}
	return nil
}

func (e *Engine) watching(root string) error {
	return e.watchTree(root, nil)
}

// watchSet holds the paths that the walks sharing it have claimed.
type watchSet struct {
	sync.Map
	// skipCache is set once air is running. The files found then may have an event that
	// is still to be handled, and caching them first would make it look like nothing changed.
	skipCache bool
}

func (e *Engine) watchTree(root string, onFile func(string)) error {
	return e.watchTreeUnique(root, onFile, &watchSet{skipCache: true})
}

func (e *Engine) watchTreeUnique(root string, onFile func(string), registered *watchSet) error {
	// WalkDir lists a directory after the callback has watched it. Walk lists it first, and
	// would miss what is added to a new directory in between.
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, _ error) error {
		// NOTE: path is absolute
		if entry != nil && !entry.IsDir() {
			explicit := e.checkIncludeFile(path)
			if explicit {
				if err := e.watchPath(path, registered); err != nil {
					return err
				}
			}
			if entry.Type().IsRegular() {
				parent := filepath.Dir(path)
				inDir, _ := e.checkIncludeDir(parent)
				if explicit || inDir || e.inRuleDir(parent) {
					e.rememberFile(path)
					if onFile != nil {
						onFile(path)
					}
				}
			}
			return nil
		}
		// exclude tmp dir
		if e.isTmpDir(path) {
			e.watcherLog("!exclude %s", e.config.rel(path))
			return filepath.SkipDir
		}
		// exclude testdata dir
		if e.isTestDataDir(path) {
			e.watcherLog("!exclude %s", e.config.rel(path))
			return filepath.SkipDir
		}
		// exclude hidden directories like .git, .idea, etc. The walk root is
		// exempt: it is the directory the user asked to watch, and its own name
		// (e.g. ~/.myproject) says nothing about whether it should be watched.
		if path != root && isHiddenDirectory(path) {
			return filepath.SkipDir
		}
		// exclude user specified directories, except a rule's own include_dir:
		// rules watch their dirs even when the main build excludes them
		if e.isExcludeDir(path) && !e.isRuleDir(path) {
			e.watcherLog("!exclude %s", e.config.rel(path))
			return filepath.SkipDir
		}
		isIn, walkDir := e.checkIncludeDir(path)
		if e.inRuleDir(path) {
			isIn, walkDir = true, true
		}
		if !walkDir {
			e.watcherLog("!exclude %s", e.config.rel(path))
			return filepath.SkipDir
		}
		if isIn {
			return e.watchPath(path, registered)
		}
		return nil
	})
}

// cacheFileChecksums calculates and stores checksums for each non-excluded file it finds from root.
func (e *Engine) cacheFileChecksums(root string, registered *watchSet) error {
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			if info == nil {
				return err
			}
			// Walk only reports an error with info for a directory it cannot list.
			return filepath.SkipDir
		}

		if !info.Mode().IsRegular() {
			if e.isTmpDir(path) || e.isTestDataDir(path) || (path != root && isHiddenDirectory(path)) || e.isExcludeDir(path) {
				e.watcherDebug("!exclude checksum %s", e.config.rel(path))
				if !info.IsDir() {
					// For a non-directory, such as a symlink named .env,
					// SkipDir would skip the rest of its parent directory.
					return nil
				}
				return filepath.SkipDir
			}

			// Follow symbolic link
			if e.config.Build.FollowSymlink && (info.Mode()&os.ModeSymlink) > 0 {
				// A link that can't be resolved has nothing to watch. Returning
				// the error would leave the remaining files uncached.
				var linkInfo os.FileInfo
				link, err := filepath.EvalSymlinks(path)
				if err == nil {
					linkInfo, err = os.Stat(link)
				}
				if err != nil {
					e.watcherDebug("can't follow symlink %s: %v", e.config.rel(path), err)
					return nil
				}
				if linkInfo.IsDir() {
					return e.watchPath(link, registered)
				}
				return nil
			}
		}

		if e.isExcludeFile(path) || !e.isIncludeExt(path) && !e.checkIncludeFile(path) {
			e.watcherDebug("!exclude checksum %s", e.config.rel(path))
			return nil
		}

		excludeRegex, _ := e.isExcludeRegex(path)
		if excludeRegex {
			e.watcherDebug("!exclude checksum %s", e.config.rel(path))
			return nil
		}

		// update the checksum cache for the current file
		if !registered.skipCache {
			e.primeChecksum(path)
		}

		return nil
	})
}

func (e *Engine) rewatchFile(name string) {
	delay := time.Millisecond * 100
	maxRetries := 5

	for i := 0; i < maxRetries; i++ {
		time.Sleep(delay)
		err := e.watcher.Add(name)
		if err == nil {
			return
		}

		delay *= 2
	}
	e.watcherLog("failed to rewatch %s after %d retries", name, maxRetries)

}

func (e *Engine) watchPath(path string, registered *watchSet) error {
	// A symlink can lead a checksum scan back to its starting directory.
	// Claim the path before starting another scan, even if the watcher accepts duplicates.
	if _, loaded := registered.LoadOrStore(path, struct{}{}); loaded {
		return nil
	}
	e.watchedPaths.Store(path, struct{}{})
	if err := e.watcher.Add(path); err != nil {
		// Keep walking a restored directory so its new children get watches too.
		if errors.Is(err, filenotify.ErrWatchExists) {
			return nil
		}
		registered.Delete(path)
		e.watcherLog("failed to watch %s, error: %s", path, err.Error())
		return err
	}
	e.watcherLog("watching %s", e.config.rel(path))

	go func() {
		e.withLock(func() {
			e.watchers++
		})
		defer func() {
			e.withLock(func() {
				e.watchers--
			})
		}()

		if e.config.Build.ExcludeUnchanged {
			err := e.cacheFileChecksums(path, registered)
			if err != nil {
				e.watcherLog("error building checksum cache: %v", err)
			}
		}

		for {
			select {
			case <-e.watcherStopCh:
				return
			case ev, ok := <-e.watcher.Events():
				if !ok {
					return
				}
				e.mainDebug("event: %+v", ev)
				if !validEvent(ev) {
					break
				}
				if isDir(ev.Name) {
					e.watchNewDir(ev)
					break
				}
				if _, err := os.Lstat(ev.Name); errors.Is(err, os.ErrNotExist) {
					e.queueFilesOfGoneDir(ev.Name)
				} else {
					e.rememberFile(ev.Name)
				}
				e.queueFileEvent(ev.Name, renameOrRemoveEvent(ev), false)
			case err, ok := <-e.watcher.Errors():
				if !ok {
					return
				}
				e.watcherLog("error: %s", err.Error())
			}
		}
	}()
	return nil
}

// rememberFile keeps a file that can start a build or a rule in knownFiles.
// queueFileEvent checks the other filters when the file is queued.
func (e *Engine) rememberFile(path string) {
	if e.isIncludeExt(path) || e.checkIncludeFile(path) || e.matchRuleIndex(path) >= 0 {
		e.knownFiles.Store(path, struct{}{})
	}
}

// queueFilesOfGoneDir queues the files of a directory that no longer exists.
// A directory that was moved, e.g. to the trash, only reports its own name,
// and so does a deleted one when polling.
func (e *Engine) queueFilesOfGoneDir(path string) {
	e.knownFiles.Delete(path)
	// Skip the search for the many paths that are not directories.
	if _, ok := e.watchedPaths.LoadAndDelete(path); !ok {
		return
	}
	if e.returnsUnnoticed(path) {
		go e.rewatchDirOnReturn(path)
	}
	prefix := path + string(filepath.Separator)
	e.knownFiles.Range(func(key, _ any) bool {
		if file, ok := key.(string); ok && strings.HasPrefix(file, prefix) {
			e.knownFiles.Delete(file)
			e.queueFileEvent(file, false, false)
		}
		return true
	})
}

// returnsUnnoticed reports whether dir is a configured directory whose parent is not watched.
// No event tells when such a directory is created again, e.g. by switching git branches. Polling
// notices that by itself.
func (e *Engine) returnsUnnoticed(dir string) bool {
	build := &e.config.Build
	if build.Poll {
		return false
	}
	if !slices.Contains(build.includeDirAbs, dir) && !slices.Contains(build.extraIncludeDirs, dir) && !e.isRuleDir(dir) {
		return false
	}
	_, ok := e.watchedPaths.Load(filepath.Dir(dir))
	return !ok
}

// dirReturnInterval is how often to check whether a directory that is gone exists again.
const dirReturnInterval = 500 * time.Millisecond

// rewatchDirOnReturn waits until dir exists again, then watches it and queues its files.
func (e *Engine) rewatchDirOnReturn(dir string) {
	ticker := time.NewTicker(dirReturnInterval)
	defer ticker.Stop()
	for !isDir(dir) {
		select {
		case <-e.exitCh:
			return
		case <-ticker.C:
		}
	}
	e.watchDir(dir, true)
}

func (e *Engine) queueFileEvent(filename string, rewatch, discovered bool) {
	// Rules take precedence over the main build, including for files
	// discovered when a newly watched directory already contains them.
	if idx := e.matchRuleIndex(filename); idx >= 0 {
		e.watcherDebug("%s matches rule %s", e.config.rel(filename), e.config.Build.Rules[idx].Name)
		if _, ok := e.ownWatchRuleFiles.Load(filename); ok && rewatch {
			go e.rewatchFile(filename)
		}
		select {
		case e.ruleEventChs[idx] <- filename:
		default:
			// A run is already queued.
		}
		return
	}
	if e.isExcludeFile(filename) {
		return
	}
	// A rule can watch a directory the main build would have skipped.
	// Unmatched files still follow the main build's directory filters.
	if dir := filepath.Dir(filename); e.inRuleDir(dir) {
		if included, _ := e.checkIncludeDir(dir); !included && !e.checkIncludeFile(filename) {
			return
		}
		// include_file opts a file back in, even from an excluded directory.
		if !e.checkIncludeFile(filename) {
			relDir := e.config.rel(dir)
			for _, excluded := range e.config.Build.ExcludeDir {
				if isSubPath(excluded, relDir) {
					return
				}
			}
		}
	}
	excludeRegex, _ := e.isExcludeRegex(filename)
	if excludeRegex || (!e.isIncludeExt(filename) && !e.checkIncludeFile(filename)) {
		return
	}
	// Rewatch an explicitly watched file after an atomic editor save.
	if rewatch && e.checkIncludeFile(filename) {
		go e.rewatchFile(filename)
	}
	e.watcherDebug("%s has changed", e.config.rel(filename))
	select {
	case e.eventCh <- buildEvent{filename: filename, discovered: discovered}:
	case <-e.exitCh:
	}
}

func (e *Engine) watchNewDir(ev fsnotify.Event) {
	dir := ev.Name
	if e.isTmpDir(dir) {
		return
	}
	if e.isTestDataDir(dir) {
		return
	}
	if isHiddenDirectory(dir) || (e.isExcludeDir(dir) && !e.isRuleDir(dir)) {
		e.watcherLog("!exclude %s", e.config.rel(dir))
		return
	}
	if removeEvent(ev) {
		// The event may be stale: the directory was renamed away and
		// restored before it was handled. Keep the watch then, since an
		// external include_dir's parent is not watched and no Create event
		// would re-add it, leaving later edits unnoticed.
		if isDir(dir) {
			// A directory that was deleted and created again has lost its watch.
			if e.returnsUnnoticed(dir) {
				go e.watchDir(dir, true)
			}
			return
		}
		if err := e.watcher.Remove(dir); err != nil {
			e.watcherLog("failed to stop watching %s, error: %s", dir, err.Error())
		}
		return
	}
	go e.watchDir(dir, ev.Has(fsnotify.Create))
}

// watchDir watches dir and the directories in it, and queues their files if queueFiles is set.
func (e *Engine) watchDir(dir string, queueFiles bool) {
	var onFile func(string)
	if queueFiles {
		onFile = func(path string) { e.queueFileEvent(path, false, true) }
	}
	if err := e.watchTree(dir, onFile); err != nil {
		e.watcherLog("failed to watching %s, error: %s", dir, err.Error())
	}
}

// primeChecksum records a file's current checksum without waiting for any
// in-flight write. Used when seeding the cache at startup, where nothing is
// being written and every wait would be pure startup latency, and when flushing
// events, where the build must not wait. An unreadable or empty file has no
// stored checksum afterwards.
func (e *Engine) primeChecksum(filename string) {
	checksum, err := fileChecksum(filename)
	if err != nil {
		e.watcherDebug("can't cache checksum for %s: %v", e.config.rel(filename), err)
		e.fileChecksums.forget(filename)
		return
	}
	e.fileChecksums.updateFileChecksum(filename, checksum)
}

func (e *Engine) isModified(filename string) bool {
	newChecksum, err := settledFileChecksum(filename)
	if err != nil {
		e.watcherDebug("can't determine if file was changed: %v - assuming it did", err)
		// The next build sees a deleted or empty file. Forget the old checksum,
		// so that restoring the same contents counts as a change.
		e.fileChecksums.forget(filename)
		return true
	}

	if e.fileChecksums.updateFileChecksum(filename, newChecksum) {
		e.watcherDebug("stored checksum for %s: %s", e.config.rel(filename), newChecksum)
		return true
	}

	return false
}

// Endless loop and never return
func (e *Engine) start() {
	if e.config.Proxy.Enabled {
		go e.proxy.run(func(addr net.Addr) {
			e.mainLog("Proxy server listening on http://%s", addr)
		}, e.exiter)
	}

	e.running.Store(true)

	for i := range e.config.Build.Rules {
		go e.runRule(i)
	}

	firstRunCh := make(chan bool, 1)
	firstRunCh <- true

	for {
		select {
		case <-e.exitCh:
			e.mainDebug("exit in start")
			return
		case event := <-e.eventCh:
			filename := event.filename
			if !e.isIncludeExt(filename) && !e.checkIncludeFile(filename) {
				continue
			}
			if e.config.Build.ExcludeUnchanged {
				// New files change the build input set even if watch setup
				// already cached their contents.
				if !e.isModified(filename) && !event.discovered {
					e.mainLog("skipping %s because contents unchanged", e.config.rel(filename))
					continue
				}
			}

			// cannot set buildDelay to 0, because when the write multiple events received in short time
			// it will start Multiple buildRuns: https://github.com/air-verse/air/issues/473
			time.Sleep(e.config.buildDelay())
			e.flushEvents()

			if e.config.Screen.ClearOnRebuild {
				if e.config.Screen.KeepScroll {
					// https://stackoverflow.com/questions/22891644/how-can-i-clear-the-terminal-screen-in-go
					fmt.Print("\033[2J")
				} else {
					// https://stackoverflow.com/questions/5367068/clear-a-terminal-screen-for-real/5367075#5367075
					fmt.Print("\033c")
				}
			}

			e.mainLog("%s has changed", e.config.rel(filename))
		case <-firstRunCh:
			// go down
		}

		go e.buildRun(e.supersedeBuild())
	}
}

// supersedeBuild closes the newest build's stop channel and returns a new one for the next build.
func (e *Engine) supersedeBuild() <-chan struct{} {
	stopCh := make(chan struct{})
	e.withLock(func() {
		if e.buildStopCh != nil {
			close(e.buildStopCh)
		}
		e.buildStopCh = stopCh
	})
	return stopCh
}

func (e *Engine) loadEnvFile() {
	if len(e.config.EnvFiles) == 0 {
		return
	}

	// Parse all files before applying any values so a syntax error in a later
	// file leaves the previous environment intact.
	parsed := make([]map[string]string, 0, len(e.config.EnvFiles))
	for _, envPath := range e.config.EnvFiles {
		if !filepath.IsAbs(envPath) {
			envPath = filepath.Join(e.config.Root, envPath)
		}
		file, err := os.Open(envPath)
		if err != nil {
			if os.IsNotExist(err) {
				e.mainDebug("env file %q does not exist, skipping", envPath)
			} else {
				e.runnerLog("failed to open env file %q: %s", envPath, err.Error())
			}
			continue
		}
		defer file.Close()
		fileEnv, err := godotenv.Parse(file)
		if err != nil {
			// Parser errors quote the file contents, which may hold secrets.
			// Only read errors are safe to log.
			detail := "invalid syntax"
			var pathErr *os.PathError
			if errors.As(err, &pathErr) {
				detail = err.Error()
			}
			e.runnerLog("failed to parse env file %q: %s", envPath, detail)
			return
		}
		parsed = append(parsed, fileEnv)
	}

	newEnv := make(map[string]string, len(e.loadedEnv))
	for _, fileEnv := range parsed {
		for k, v := range fileEnv {
			if v, tracked := e.globalEnv[k]; !tracked {
				origVal, exists := os.LookupEnv(k)
				if exists {
					// not used yet, but might be useful for a future "override" feature
					e.globalEnv[k] = &origVal
					continue // untracked env values are likely global - don't override them
				}
				// on first encounter of a key, if no global value exists, mark as nil so
				// that on next load of .env file, globalEnv map value will not be overwritten
				e.globalEnv[k] = nil
			} else if tracked && v != nil {
				// only set values from file if not already present in the environment
				e.mainDebug("key %q already exists in the environment, skipping", k)
				continue
			}
			if err := os.Setenv(k, v); err != nil {
				e.runnerLog("failed to set env key %q: %s", k, err.Error())
			}
			newEnv[k] = v
		}
	}

	// unset any keys that were removed from .env file,
	// but ignore those that were set before air was run
	for k := range e.loadedEnv {
		if _, exists := newEnv[k]; !exists {
			if orig := e.globalEnv[k]; orig == nil {
				if err := os.Unsetenv(k); err != nil {
					e.runnerLog("failed to restore env key %q: %s", k, err.Error())
				}
			}
		}
	}

	e.loadedEnv = newEnv
}

// buildRun builds and restarts the bin unless stopCh is closed first, which means a newer build
// superseded this one. Closing stopCh also kills a running pre_cmd or cmd, so the newer build
// does not wait for it.
func (e *Engine) buildRun(stopCh <-chan struct{}) {
	e.buildMu.Lock()
	defer e.buildMu.Unlock()

	if e.buildCanceled(stopCh, "before pre_cmd") {
		return
	}

	e.stopBinBeforeBuildIfNeeded(runtime.GOOS)

	e.loadEnvFile()

	if err := e.runPreCmd(stopCh); err != nil {
		// A canceled pre_cmd was killed, so its error is not worth reporting.
		if e.buildCanceled(stopCh, "after pre_cmd") {
			return
		}
		e.runnerLog("failed to execute pre_cmd: %s", err.Error())
		if e.config.Build.StopOnError {
			e.stopBin()
			return
		}
	}
	bin, oldBin := e.snapshotBuildOutput()
	if output, err := e.building(stopCh); err != nil {
		if e.buildCanceled(stopCh, "after build") {
			e.removePartialBin(bin, oldBin)
			return
		}
		e.buildLog("failed to build, error: %s", err.Error())
		_ = e.writeBuildErrorLog(err.Error())
		if e.config.Build.StopOnError {
			// It only makes sense to run it if we stop on error. Otherwise when
			// running the binary again the error modal will be overwritten by
			// the reload.
			e.stopBin()
			if e.config.Proxy.Enabled {
				e.proxy.BuildFailed(BuildFailedMsg{
					Error:   err.Error(),
					Command: e.config.Build.Cmd,
					Output:  output,
				})
			}
			return
		}
	}

	if e.buildCanceled(stopCh, "after build") {
		return
	}

	e.stopBin()

	// runBin logs a failed start itself.
	_ = e.runBin()
}

// buildCanceled reports whether a newer build superseded this one or air is exiting. Either way
// the build must not touch the bin or report its result.
func (e *Engine) buildCanceled(stopCh <-chan struct{}, stage string) bool {
	select {
	case <-stopCh:
		return true
	case <-e.exitCh:
		e.mainDebug("exit in buildRun %s", stage)
		return true
	default:
		return false
	}
}

// Recognize simple go build commands, including the quoted paths Air generates.
// Leave ambiguous shell commands alone rather than guessing which file they write.
var goBuildOutput = regexp.MustCompile(`^go build -o[ =]("[\w./\\: -]+"|[\w./\\:-]+)(?:[ \t]+[\w./\\:]+)*$`)

// snapshotBuildOutput only considers direct outputs in Air's temporary directory.
// A command resolved through PATH or full_bin may launch a separately installed tool.
func (e *Engine) snapshotBuildOutput() (string, os.FileInfo) {
	bin := e.config.binPath()
	if e.config.Build.entrypointFromPath || e.config.Build.FullBin != "" ||
		filepath.Ext(bin) != ".exe" || filepath.Dir(bin) != filepath.Clean(e.config.tmpPath()) {
		return "", nil
	}

	// Even a launcher inside tmp_dir can be a different file from the output.
	match := goBuildOutput.FindStringSubmatch(e.config.Build.Cmd)
	if match == nil {
		return "", nil
	}
	output, err := filepath.Abs(strings.Trim(match[1], `"`))
	if err != nil || output != bin {
		return "", nil
	}
	return snapshotExecutable(bin)
}

func snapshotExecutable(bin string) (string, os.FileInfo) {
	info, err := os.Lstat(bin)
	if errors.Is(err, os.ErrNotExist) {
		return bin, nil
	}
	// An unknown previous state is not evidence that the build created the file.
	if err != nil || !info.Mode().IsRegular() {
		return "", nil
	}
	return bin, info
}

// partialBinRemoveTimeout bounds how long to wait for a killed build to release the bin.
const partialBinRemoveTimeout = time.Second

// removePartialBin removes a .exe bin that a killed build changed. On Windows go build copies its
// output into place, so a kill can leave a truncated bin. The build ID near its start survives, so
// the next go build would consider it up to date and never repair it. oldBin describes the bin
// before the build, nil if there was none; an unchanged bin is kept.
func (e *Engine) removePartialBin(bin string, oldBin os.FileInfo) {
	if bin == "" {
		return
	}
	for deadline := time.Now().Add(partialBinRemoveTimeout); ; time.Sleep(20 * time.Millisecond) {
		newBin, err := os.Lstat(bin)
		if err != nil || !newBin.Mode().IsRegular() {
			return
		}
		if oldBin != nil && newBin.Size() == oldBin.Size() && newBin.ModTime().Equal(oldBin.ModTime()) {
			return
		}
		// The killed process may still hold the file for a moment.
		if err = os.Remove(bin); err == nil {
			return
		}
		if time.Now().After(deadline) {
			e.buildLog("failed to remove partial %s, error: %s", e.config.rel(bin), err.Error())
			return
		}
	}
}

func shouldStopBinBeforeBuild(goos string) bool {
	return goos == PlatformWindows
}

func (e *Engine) stopBinBeforeBuildIfNeeded(goos string) {
	// Windows locks running executables, so direct builds to entrypoint need
	// the old process stopped before build.cmd can overwrite the binary.
	if shouldStopBinBeforeBuild(goos) {
		e.stopBin()
	}
}

func (e *Engine) flushEvents() {
	for {
		select {
		case event := <-e.eventCh:
			e.mainDebug("flushing events")
			// The next build includes this change, so its checksum must be stored
			// too. Otherwise a later revert of the file looks unchanged.
			if e.config.Build.ExcludeUnchanged {
				e.primeChecksum(event.filename)
			}
		default:
			return
		}
	}
}

// killOnStop kills cmd's process tree if stopCh or exitCh closes before cmd exits. A nil stopCh
// never kills. Call the returned func once cmd has exited.
func (e *Engine) killOnStop(cmd *exec.Cmd, stopCh <-chan struct{}) (exited func()) {
	if stopCh == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-stopCh:
		case <-e.exitCh:
		case <-done:
			return
		}
		pid := cmd.Process.Pid
		e.mainDebug("killing canceled command, pid %d", pid)
		if err := killProcessTree(pid); err != nil {
			e.mainDebug("failed to kill PID %d, error: %s", pid, err.Error())
		}
	}()
	return func() { close(done) }
}

// utility to execute commands, such as cmd & pre_cmd. Closing stopCh kills the command.
func (e *Engine) runCommand(command string, stopCh <-chan struct{}) error {
	cmd, err := e.startCmd(command)
	if err != nil {
		return err
	}
	exited := e.killOnStop(cmd, stopCh)
	defer exited()

	// wait for command to finish
	return cmd.Wait()
}

// buildOutputWaitDelay bounds how long a captured build waits for its output pipes to close after
// the build command exits.
const buildOutputWaitDelay = time.Second

// captureBuildOutput reports whether a failed build's output is shown in the proxy, which is the
// only consumer of the captured output.
func (e *Engine) captureBuildOutput() bool {
	return e.config.Proxy.Enabled && e.config.Build.StopOnError
}

// runCommandCopyOutput runs a build command and returns the tail of its output. Capturing pipes
// the output, so the command no longer writes to the terminal directly and tools may drop colors.
// Output is therefore only captured when it is used, otherwise "" is returned.
func (e *Engine) runCommandCopyOutput(command string, stopCh <-chan struct{}) (string, error) {
	if !e.captureBuildOutput() {
		return "", e.runCommand(command, stopCh)
	}

	var captured tailBuffer
	cmd := e.newCmd(command)
	cmd.Stdout = io.MultiWriter(os.Stdout, &captured)
	cmd.Stderr = io.MultiWriter(os.Stderr, &captured)
	// A background process started by the command inherits the output pipes. Without a delay,
	// Wait would block until that process exits.
	cmd.WaitDelay = buildOutputWaitDelay
	if err := cmd.Start(); err != nil {
		return "", err
	}
	exited := e.killOnStop(cmd, stopCh)
	defer exited()

	err := cmd.Wait()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The command succeeded and only a background process still held the pipes.
		err = nil
	}
	return captured.String(), err
}

// run cmd option in .air.toml
func (e *Engine) building(stopCh <-chan struct{}) (string, error) {
	e.buildLog("building...")
	output, err := e.runCommandCopyOutput(e.config.Build.Cmd, stopCh)
	if err != nil {
		return output, err
	}
	return output, nil
}

// run pre_cmd option in .air.toml
func (e *Engine) runPreCmd(stopCh <-chan struct{}) error {
	for _, command := range e.config.Build.PreCmd {
		e.runnerLog("> %s", command)
		err := e.runCommand(command, stopCh)
		if err != nil {
			return err
		}
	}
	return nil
}

// run post_cmd option in .air.toml
func (e *Engine) runPostCmd() error {
	for _, command := range e.config.Build.PostCmd {
		e.runnerLog("> %s", command)
		err := e.runCommand(command, nil)
		if err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) runBin() error {
	return e.runBinWithKill(e.killCmd)
}

func (e *Engine) runBinWithKill(killCmd func(*exec.Cmd) (int, error)) error {
	// killFunc returns a chan of chan of int that should be used to shutdown the bin currently being run
	// The chan int that is passed in will be used to signal completion of the shutdown
	killFunc := func(cmd *exec.Cmd, processExit <-chan struct{}) chan<- chan int {
		// Buffered: stopBin sends while it holds the lock that the processExit case below needs, so
		// an unbuffered send would deadlock when the bin exits at that moment.
		shutdown := make(chan chan int, 1)
		var closer chan int

		go func() {
			select {
			case closer = <-shutdown:
				// The shell can exit while killCmd is still waiting for descendants.
				// stopBin already canceled reruns. Acknowledge shutdown only after killCmd returns.
				defer close(closer)
			case <-processExit:
				// the process is exited, return
				e.withLock(func() {
					// Avoid deadlocking any racing shutdown request
					select {
					case c := <-shutdown:
						close(c)
					default:
					}
					// The next bin may already be registered when it is started without a delay.
					if e.binStopCh == shutdown {
						e.binStopCh = nil
					}
				})
				return
			}

			e.mainDebug("trying to kill pid %d, cmd %+v", cmd.Process.Pid, cmd.Args)

			pid, err := killCmd(cmd)
			if err != nil {
				e.mainDebug("failed to kill PID %d, error: %s", pid, err.Error())
				if cmd.ProcessState != nil && !cmd.ProcessState.Exited() {
					// Pass a non zero exit code to the closer to delegate the
					// decision wether to os.Exit or not
					closer <- 1
				}
			} else {
				e.mainDebug("cmd killed, pid: %d", pid)
			}
		}()

		return shutdown
	}

	e.runnerLog("running...")

	rerunStopCh := make(chan struct{})
	e.withLock(func() {
		e.rerunStopCh = rerunStopCh
	})
	// startBin starts the bin and registers its killFunc before returning, so a stopBin that follows
	// runBin always finds the bin to stop.
	startBin := func() (*exec.Cmd, chan struct{}, bool) {
		// Hold the lock from the check to the registration, so stopBin cannot run in between.
		e.mu.Lock()
		defer e.mu.Unlock()
		select {
		case <-rerunStopCh:
			return nil, nil, false
		default:
		}

		formattedBin := formatPath(e.config.runnerBin())
		command := strings.Join(append([]string{formattedBin}, e.runArgs...), " ")
		if len(e.config.Build.Entrypoint) > 0 && len(e.config.Build.FullBin) == 0 {
			command = entrypointCommand(e.config.runnerBin(), e.runArgs...)
		}
		cmd, err := e.startCmd(command)
		if err != nil {
			e.mainLog("failed to start %s, error: %s", e.config.rel(e.config.binPath()), err.Error())
			return nil, nil, false
		}

		processExit := make(chan struct{})
		e.mainDebug("running process pid %v", cmd.Process.Pid)

		e.binStopCh = killFunc(cmd, processExit)

		return cmd, processExit, true
	}

	cmd, processExit, ok := startBin()
	if !ok {
		return nil
	}
	go func() {

		defer func() {
			select {
			case <-e.exitCh:
				e.mainDebug("exit in runBin")
			default:
			}
		}()

		for {
			if e.config.Proxy.Enabled {
				e.mainDebug("reloading proxy")
				e.proxy.Reload()
			}

			state, _ := cmd.Process.Wait()
			close(processExit)

			switch state.ExitCode() {
			case 0:
				e.runnerLog("Process Exit with Code 0")
			case -1:
				// because when we use ctrl + c to stop will return -1
			default:
				e.runnerLog("Process Exit with Code: %v", state.ExitCode())
			}

			if !e.config.Build.Rerun {
				return
			}
			select {
			case <-rerunStopCh:
				return
			case <-time.After(e.config.rerunDelay()):
			}
			if cmd, processExit, ok = startBin(); !ok {
				return
			}
		}
	}()

	return nil
}

func (e *Engine) stopBin() {
	e.mainDebug("initiating shutdown sequence")
	start := time.Now()
	e.mainDebug("shutdown completed in %v", time.Since(start))

	exitCode := make(chan int)

	e.withLock(func() {
		if e.rerunStopCh != nil {
			close(e.rerunStopCh)
			e.rerunStopCh = nil
		}
		if e.binStopCh != nil {
			e.mainDebug("sending shutdown command to killfunc")
			e.binStopCh <- exitCode
			e.binStopCh = nil
		} else {
			close(exitCode)
		}
	})

	select {
	case ret := <-exitCode:
		if ret != 0 {
			e.exiter.Exit(ret) // Use exiter instead of direct os.Exit, it's for tests purpose.
		}
	case <-time.After(e.config.stopBinTimeout()):
		e.mainDebug("timed out waiting for process exit")
	}
}

func (e *Engine) cleanup() {
	e.mainLog("cleaning...")
	defer e.mainLog("see you again~")
	defer e.mainDebug("exited")

	if e.config.Proxy.Enabled {
		e.mainDebug("powering down the proxy...")
		if err := e.proxy.Stop(); err != nil {
			e.mainLog("failed to stop proxy: %+v", err)
		}
	}

	// Wait for the running build, which exitCh cancels, so it cannot start a bin after this stopBin.
	e.mainDebug("waiting for buildRun...")
	e.buildMu.Lock()
	e.stopBin()
	e.buildMu.Unlock()
	e.mainDebug("waiting for close watchers..")

	e.withLock(func() {
		for i := 0; i < int(e.watchers); i++ {
			e.watcherStopCh <- true
		}
	})

	var err error
	if err = e.watcher.Close(); err != nil {
		e.mainLog("failed to close watcher, error: %s", err.Error())
	}

	e.mainDebug("waiting for clean ...")

	if e.config.Misc.CleanOnExit {
		if err = e.deleteTmpDir(); err != nil && !errors.Is(err, os.ErrNotExist) {
			e.mainLog("failed to delete tmp dir, err: %+v", err)
		}
	}

	e.running.Store(false)
}

// deleteTmpDir deletes tmp_dir unless it is or may contain the project. The check
// and the deletion share a handle on the parent directory, so swapping a symlink
// in the path in between cannot redirect the deletion.
func (e *Engine) deleteTmpDir() error {
	tmp := e.config.tmpPath()
	parent, name, err := openParent(tmp)
	if err != nil {
		return err
	}
	defer parent.Close()

	// A symlink is not followed, as RemoveAll only removes the link itself.
	info, err := parent.Lstat(name)
	if err != nil {
		return err
	}
	holds, err := e.config.holdsProject(info)
	if err != nil {
		e.mainLog("not deleting %s: cannot check if it contains the project or working directory: %v", tmp, err)
		return nil
	}
	if holds {
		e.mainLog("not deleting %s: it contains the project or working directory", tmp)
		return nil
	}
	e.mainLog("deleting %s", tmp)
	return parent.RemoveAll(name)
}

// Stop the air
func (e *Engine) Stop() {
	if err := e.runPostCmd(); err != nil {
		e.runnerLog("failed to execute post_cmd, error: %s", err.Error())
	}
	close(e.exitCh)
}
