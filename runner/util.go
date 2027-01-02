package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	sliceCmdArgSeparator = ","
	// extWildcard is used in include_ext to match all file extensions
	extWildcard = "*"
	// keep last 64KiB for build failure overlay
	maxCapturedOutputSize = 64 << 10
)

func (e *Engine) mainLog(format string, v ...interface{}) {
	if e.config.Log.Silent {
		return
	}
	e.logWithLock(func() {
		e.logger.main()(format, v...)
	})
}

func (e *Engine) mainDebug(format string, v ...interface{}) {
	if e.config.Log.Silent {
		return
	}
	if e.debugMode {
		e.mainLog(format, v...)
	}
}

func (e *Engine) buildLog(format string, v ...interface{}) {
	if e.config.Log.Silent {
		return
	}
	if e.debugMode || !e.config.Log.MainOnly {
		e.logWithLock(func() {
			e.logger.build()(format, v...)
		})
	}
}

func (e *Engine) runnerLog(format string, v ...interface{}) {
	if e.config.Log.Silent {
		return
	}
	if e.debugMode || !e.config.Log.MainOnly {
		e.logWithLock(func() {
			e.logger.runner()(format, v...)
		})
	}
}

func (e *Engine) watcherLog(format string, v ...interface{}) {
	if e.config.Log.Silent {
		return
	}
	if e.debugMode || !e.config.Log.MainOnly {
		e.logWithLock(func() {
			e.logger.watcher()(format, v...)
		})
	}
}

func (e *Engine) watcherDebug(format string, v ...interface{}) {
	if e.config.Log.Silent {
		return
	}
	if e.debugMode {
		e.watcherLog(format, v...)
	}
}

func (e *Engine) isTmpDir(path string) bool {
	return path == e.config.tmpPath()
}

func (e *Engine) isTestDataDir(path string) bool {
	return path == e.config.testDataPath()
}

func isHiddenDirectory(path string) bool {
	return len(path) > 1 && strings.HasPrefix(filepath.Base(path), ".") && filepath.Base(path) != ".."
}

func cleanPath(path string) string {
	return strings.TrimSuffix(strings.TrimSpace(path), "/")
}

// cleanRelPath normalizes a path entry from the config the way include_dir
// entries are normalized, so that "./vendor" or "web//node_modules" match the
// relative paths they are compared with. Empty entries stay empty.
func cleanRelPath(path string) string {
	path = cleanPath(path)
	if path == "" {
		return path
	}
	return filepath.Clean(path)
}

// normalizeIncludeExts strips surrounding space and one leading dot from
// include_ext entries in place, so ".go" matches the same files as "go".
// The "*" wildcard is left alone.
func normalizeIncludeExts(exts []string) {
	for i, ext := range exts {
		ext = strings.TrimSpace(ext)
		if trimmed := strings.TrimPrefix(ext, "."); trimmed != extWildcard {
			ext = trimmed
		}
		exts[i] = ext
	}
}

func isSubPath(base, target string) bool {
	if base == "" || target == "" {
		return false
	}
	base = filepath.Clean(base)
	target = filepath.Clean(target)
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	rel = filepath.Clean(rel)
	prefix := ".." + string(os.PathSeparator)
	return rel != ".." && !strings.HasPrefix(rel, prefix)
}

func (e *Engine) isExcludeDir(path string) bool {
	cleanName := cleanPath(e.config.rel(path))
	for _, d := range e.config.Build.ExcludeDir {
		if cleanName == d {
			return true
		}
	}
	return false
}

// return isIncludeDir, walkDir
func (e *Engine) checkIncludeDir(path string) (bool, bool) {
	path = filepath.Clean(path)

	if len(e.config.Build.includeDirAbs) == 0 {
		return true, true
	}

	if !isSubPath(e.config.Root, path) {
		return true, true
	}

	walkDir := false
	for _, dir := range e.config.Build.includeDirAbs {
		dir = filepath.Clean(dir)
		if isSubPath(dir, path) {
			return true, true
		}
		if isSubPath(path, dir) {
			walkDir = true
		}
	}
	return false, walkDir
}

func (e *Engine) checkIncludeFile(path string) bool {
	cleanName := cleanPath(e.config.rel(path))
	iFile := e.config.Build.IncludeFile
	if len(iFile) == 0 { // ignore empty
		return false
	}
	if cleanName == "." {
		return false
	}
	for _, d := range iFile {
		if d == cleanName {
			return true
		}
	}
	return false
}

func (e *Engine) isIncludeExt(path string) bool {
	ext := filepath.Ext(path)
	for _, v := range e.config.Build.IncludeExt {
		if strings.TrimSpace(v) == extWildcard {
			// Wildcard matches all files, but exclude the binary file
			return !e.isBinPath(path)
		}
		if ext == "."+strings.TrimSpace(v) {
			return true
		}
	}
	return false
}

// isBinPath checks if the given path is the binary file path
func (e *Engine) isBinPath(path string) bool {
	binPath := e.config.binPath()
	if binPath == "" {
		return false
	}
	// Normalize the path for comparison
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	absBinPath, err := filepath.Abs(binPath)
	if err != nil {
		return false
	}
	return absPath == absBinPath
}

func (e *Engine) isExcludeRegex(path string) (bool, error) {
	regexes := e.config.Build.regexCompiled
	for _, re := range regexes {
		if re.Match([]byte(path)) {
			return true, nil
		}
	}
	return false, nil
}

func (e *Engine) isExcludeFile(path string) bool {
	cleanName := cleanPath(e.config.rel(path))
	for _, d := range e.config.Build.ExcludeFile {
		matched, err := filepath.Match(d, cleanName)
		if err == nil && matched {
			return true
		}
	}
	return false
}

func (e *Engine) writeBuildErrorLog(msg string) error {
	var err error
	f, err := os.OpenFile(e.config.buildLogPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	if _, err = f.Write([]byte(msg)); err != nil {
		return err
	}
	return f.Close()
}

func (e *Engine) withLock(f func()) {
	e.mu.Lock()
	f()
	e.mu.Unlock()
}

func (e *Engine) logWithLock(f func()) {
	e.ll.Lock()
	f()
	e.ll.Unlock()
}

// startCmd starts cmd with Air's own stdout and stderr, so the child still sees a terminal and keeps
// its colors.
func (e *Engine) startCmd(cmd string) (*exec.Cmd, error) {
	c := e.newCmd(cmd)
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		return nil, err
	}
	return c, nil
}

// Expands a path, resolving any tilde prefixes, dereferencing symbolic links,
// and converting relative paths to absolute. The result will always be an
// absolute path.
// For paths that do not exist on the filesystem, the dereferencing step will
// be skipped.
// An error will be thrown if dereferencing fails due to something other than
// the path not existing on the filesystem.
func expandPath(path string) (string, error) {
	expanded := path

	if strings.HasPrefix(path, "~/") {
		// HOME is usually not set on Windows
		home := os.Getenv("HOME")
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return "", fmt.Errorf("error getting home directory for %v: %w", path, err)
			}
		}
		expanded = filepath.Join(home, path[1:])
	}

	expanded, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("error getting absolute path to %v: %w", expanded, err)
	}

	// filepath.EvalSymlinks only works on real files
	dereferenced, err := filepath.EvalSymlinks(expanded)
	if err == nil {
		return dereferenced, nil
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("unexpected error while dereferencing %v: %w", expanded, err)
	}

	return expanded, nil
}

func isDir(path string) bool {
	i, err := os.Stat(path)
	if err != nil {
		return false
	}
	return i.IsDir()
}

func validEvent(ev fsnotify.Event) bool {
	return ev.Op&fsnotify.Create == fsnotify.Create ||
		ev.Op&fsnotify.Write == fsnotify.Write ||
		ev.Op&fsnotify.Remove == fsnotify.Remove ||
		ev.Op&fsnotify.Rename == fsnotify.Rename
}

func removeEvent(ev fsnotify.Event) bool {
	return ev.Op&fsnotify.Remove == fsnotify.Remove
}

func renameOrRemoveEvent(ev fsnotify.Event) bool {
	return ev.Op&fsnotify.Remove == fsnotify.Remove ||
		ev.Op&fsnotify.Rename == fsnotify.Rename
}

func cmdPath(path string) string {
	return strings.Split(path, " ")[0]
}

func adaptToVariousPlatforms(c *Config) {
	// Fix the default configuration is not used in Windows
	// Use the unix configuration on Windows
	if runtime.GOOS == PlatformWindows {
		extName := ".exe"

		// Add .exe to the program, but not to an argument that follows it
		fields := strings.Fields(c.Build.FullBin)
		if len(fields) > 0 && !strings.Contains(strings.ToLower(c.Build.FullBin), extName) {
			if last := fields[len(fields)-1]; last != "." && !strings.HasPrefix(last, "-") {
				c.Build.FullBin += extName
			}
		}
	}
}

// errEmptyFile is returned when a file reads back as zero bytes. The read may
// have landed in the middle of somebody else's write, so no checksum is stored.
var errEmptyFile = errors.New("empty file, forcing rebuild without updating checksum")

// Writers that truncate before writing (shell redirection, os.Create, editors
// running format-on-save) leave the file at zero bytes for a moment. Reading it
// there reports a change that never happened, so give the writer a bounded
// chance to finish before deciding. See air-verse/air#527.
const (
	emptyReadRetries    = 5
	emptyReadRetryDelay = 20 * time.Millisecond
)

// fileChecksum returns a checksum for the given file's contents.
func fileChecksum(filename string) (checksum string, err error) {
	contents, err := os.ReadFile(filename)
	if err != nil {
		return "", err
	}

	// If the file is empty, an editor might've been in the process of rewriting the file when we read it.
	// This can happen often if editors are configured to run format after save.
	// Instead of calculating a checksum, return an error to force a rebuild.
	if len(contents) == 0 {
		return "", errEmptyFile
	}

	sum := sha256.Sum256(contents)
	return hex.EncodeToString(sum[:]), nil
}

// settledFileChecksum is fileChecksum for live change events, where the write
// that triggered the event may still be in flight. A file that stays empty for
// the whole retry budget is treated as genuinely empty.
func settledFileChecksum(filename string) (checksum string, err error) {
	for attempt := 0; ; attempt++ {
		checksum, err = fileChecksum(filename)
		if !errors.Is(err, errEmptyFile) || attempt == emptyReadRetries {
			return checksum, err
		}
		time.Sleep(emptyReadRetryDelay)
	}
}

// checksumMap is a thread-safe map to store file checksums.
type checksumMap struct {
	l sync.Mutex
	m map[string]string
}

// updateFileChecksum updates the filename with the given checksum if different.
func (a *checksumMap) updateFileChecksum(filename, newChecksum string) (ok bool) {
	a.l.Lock()
	defer a.l.Unlock()
	oldChecksum, ok := a.m[filename]
	if !ok || oldChecksum != newChecksum {
		a.m[filename] = newChecksum
		return true
	}
	return false
}

// forget removes the checksum stored for the filename.
func (a *checksumMap) forget(filename string) {
	a.l.Lock()
	defer a.l.Unlock()
	delete(a.m, filename)
}

// TomlInfo is a struct for toml config file
type TomlInfo struct {
	fieldPath  string
	field      reflect.StructField
	Value      *string
	fieldValue string
	usage      string
	flags      *flag.FlagSet
	name       string
}

// changed reports whether the flag value differs from the built-in default or
// the flag was given on the command line, even with its default value.
func (t TomlInfo) changed() bool {
	if t.Value == nil {
		return false
	}
	if *t.Value != t.fieldValue {
		return true
	}
	given := false
	if t.flags != nil {
		t.flags.Visit(func(f *flag.Flag) {
			if f.Name == t.name {
				given = true
			}
		})
	}
	return given
}

// validateArgs rejects flag values that cannot be parsed as the type of the
// config field they override. Flags are registered as strings, so without
// this a typo such as --build.delay abc silently becomes 0 instead of an
// error, the way the standard flag package reports a bad typed value.
func validateArgs(args map[string]TomlInfo) error {
	names := make([]string, 0, len(args))
	for name := range args {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		info := args[name]
		if !info.changed() {
			continue
		}
		value := *info.Value
		var err error
		switch {
		case info.field.Type == reflect.TypeFor[time.Duration]():
			if _, err = time.ParseDuration(value); err != nil {
				// a bare number is a millisecond count, see killDelay
				_, err = strconv.ParseInt(value, 10, 64)
			}
		case info.field.Type.Kind() == reflect.Int:
			_, err = strconv.Atoi(value)
		case info.field.Type.Kind() == reflect.Bool:
			_, err = strconv.ParseBool(value)
		}
		if err != nil {
			return fmt.Errorf("invalid value %q for flag --%s: %w", value, name, err)
		}
	}
	return nil
}

func setValue2Struct(v reflect.Value, fieldName string, value string) error {
	index := strings.Index(fieldName, ".")
	if index == -1 && len(fieldName) == 0 {
		return nil
	}
	fields := strings.Split(fieldName, ".")
	var addressableVal reflect.Value
	switch v.Type().String() {
	case "*runner.Config":
		addressableVal = v.Elem()
	default:
		addressableVal = v
	}
	if len(fields) == 1 {
		// string slice int switch case
		field := addressableVal.FieldByName(fieldName)
		switch field.Kind() {
		case reflect.String:
			field.SetString(value)
		case reflect.Slice:
			var parts []string
			if len(value) == 0 {
				parts = []string{}
			} else {
				parts = strings.Split(value, sliceCmdArgSeparator)
			}
			slice := reflect.MakeSlice(field.Type(), len(parts), len(parts))
			for i, part := range parts {
				slice.Index(i).Set(reflect.ValueOf(part))
			}
			field.Set(slice)
		case reflect.Int64:
			if field.Type() == reflect.TypeFor[time.Duration]() {
				if d, err := time.ParseDuration(value); err == nil {
					// killDelay treats raw values below one millisecond as a count of milliseconds.
					field.SetInt(int64(d.Truncate(time.Millisecond)))
					return nil
				}
			}
			i, _ := strconv.ParseInt(value, 10, 64)
			field.SetInt(i)
		case reflect.Int:
			i, _ := strconv.Atoi(value)
			field.SetInt(int64(i))
		case reflect.Bool:
			b, _ := strconv.ParseBool(value)
			field.SetBool(b)
		case reflect.Ptr:
			if field.Type().Elem().Kind() != reflect.String {
				return fmt.Errorf("unsupported pointer type %s", field.Type().Elem().Kind())
			}
			v := reflect.New(field.Type().Elem())
			v.Elem().SetString(value)
			field.Set(v)
		default:
			return fmt.Errorf("unsupported type %s", field.Kind())
		}
		return nil
	}
	field := addressableVal.FieldByName(fields[0])
	s2 := fieldName[index+1:]
	return setValue2Struct(field, s2, value)
}

// flatConfig ...
func flatConfig(stut interface{}) map[string]TomlInfo {
	m := make(map[string]TomlInfo)
	t := reflect.TypeOf(stut)
	v := reflect.ValueOf(stut)
	setTage2Map("", t, v, m, "")
	return m
}

func getFieldValueString(fieldValue reflect.Value) string {
	switch fieldValue.Kind() {
	case reflect.Slice:
		sliceLen := fieldValue.Len()
		strSlice := make([]string, sliceLen)
		for j := 0; j < sliceLen; j++ {
			strSlice[j] = fmt.Sprintf("%v", fieldValue.Index(j).Interface())
		}
		return strings.Join(strSlice, ",")
	default:
		return fmt.Sprintf("%v", fieldValue.Interface())
	}
}

func setTage2Map(root string, t reflect.Type, v reflect.Value, m map[string]TomlInfo, fieldPath string) {
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		fieldValue := v.Field(i)
		tomlVal := field.Tag.Get("toml")

		if field.Type.Kind() == reflect.Struct {
			if field.Anonymous {
				setTage2Map(root, field.Type, fieldValue, m, fieldPath)
				continue
			}
			path := fieldPath + field.Name + "."
			setTage2Map(root+tomlVal+".", field.Type, fieldValue, m, path)
			continue
		}

		if tomlVal == "" {
			continue
		}

		// slices of tables (e.g. build.rules) cannot be expressed as CLI flags
		if field.Type.Kind() == reflect.Slice && field.Type.Elem().Kind() == reflect.Struct {
			continue
		}

		// tables behind a pointer (e.g. the build.windows/darwin/linux overrides)
		// cannot be expressed as CLI flags either
		if field.Type.Kind() == reflect.Ptr && field.Type.Elem().Kind() == reflect.Struct {
			continue
		}

		tomlPath := root + tomlVal
		path := fieldPath + field.Name
		var v *string
		str := ""
		v = &str

		fieldValueStr := getFieldValueString(fieldValue)
		usage := field.Tag.Get("usage")
		m[tomlPath] = TomlInfo{field: field, Value: v, fieldPath: path, fieldValue: fieldValueStr, usage: usage}
	}
}

func joinPath(root, path string) string {
	if filepath.IsAbs(path) {
		return path
	}

	return filepath.Join(root, path)
}

func formatPath(path string) string {
	if !filepath.IsAbs(path) || !strings.Contains(path, " ") {
		return path
	}

	quotedPath := fmt.Sprintf(`"%s"`, path)

	if runtime.GOOS == PlatformWindows {
		return fmt.Sprintf(`& %s`, quotedPath)
	}

	return quotedPath
}

// quoteShellArg quotes a single entrypoint argument for the shell used by
// startCmd so it reaches the program verbatim, without word splitting or
// variable expansion.
func quoteShellArg(arg string) string {
	return quoteShellArgForOS(arg, runtime.GOOS)
}

func quoteShellArgForOS(arg, goos string) string {
	if goos == PlatformWindows {
		return "'" + strings.ReplaceAll(arg, "'", "''") + "'"
	}

	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// entrypointCommand builds the shell command for a resolved entrypoint binary
// and its arguments.
func entrypointCommand(bin string, args ...string) string {
	var b strings.Builder
	b.WriteString(formatPath(bin))
	for _, arg := range args {
		b.WriteByte(' ')
		b.WriteString(quoteShellArg(arg))
	}

	return b.String()
}

func isFilesystemRoot(path string) bool {
	return filepath.IsAbs(path) && filepath.Dir(path) == path
}

func equalPath(a, b string, caseInsensitive bool) bool {
	if caseInsensitive {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// isDangerousRoot checks if the given path is a dangerous root directory
// that could cause excessive file watching (home dir, root dir, etc.)
// Returns true and a description if the path is dangerous.
func isDangerousRoot(path string) (bool, string) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false, ""
	}
	absPath = filepath.Clean(absPath)

	// Resolve symlinks to handle platform aliases like /var -> /private/var or
	// /private/var/... (macOS).
	resolvedPath := resolveSymlinks(absPath)

	// Check filesystem root directory (e.g. "/" on Unix or "C:\\" on Windows)
	if isFilesystemRoot(absPath) || isFilesystemRoot(resolvedPath) {
		return true, fmt.Sprintf("root directory (%s)", resolvedPath)
	}

	caseInsensitive := runtime.GOOS == PlatformWindows
	matches := func(target string) bool {
		target = filepath.Clean(target)
		return equalPath(absPath, target, caseInsensitive) || equalPath(resolvedPath, resolveSymlinks(target), caseInsensitive)
	}

	// Check home directory
	home, err := os.UserHomeDir()
	if err == nil && matches(home) {
		return true, "home directory (~)"
	}

	// Check /root (root user's home, in case UserHomeDir returns something else)
	if runtime.GOOS != PlatformWindows && matches("/root") {
		return true, "/root directory"
	}

	return false, ""
}

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if overflow := len(t.buf) - maxCapturedOutputSize; overflow > 0 {
		t.buf = t.buf[overflow:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// resolveSymlinks returns path with all symlinks evaluated, or the cleaned
// path if it cannot be resolved (for example because it does not exist).
func resolveSymlinks(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return resolved
}

// openParent opens the directory that holds path, and returns it with the last
// element of path. It fails for a filesystem root, which has no parent.
func openParent(path string) (*os.Root, string, error) {
	dir, name := filepath.Split(strings.TrimRight(filepath.FromSlash(path), string(filepath.Separator)))
	if name == "" {
		return nil, "", fmt.Errorf("%s is a filesystem root", path)
	}
	if dir == "" {
		dir = "."
	}
	root, err := os.OpenRoot(dir)
	return root, name, err
}

// containsDir reports whether dir is target or one of its parents. It compares
// file identity, as the same directory can be spelled differently through
// symlinks or on case-insensitive filesystems. The parents of target as written
// are checked too, as target may have been replaced by a symlink. It fails if
// any of them cannot be looked up, as the answer is then unknown.
func containsDir(dir os.FileInfo, target string) (bool, error) {
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return false, err
	}
	for _, p := range []string{filepath.Clean(target), resolved} {
		for {
			for _, stat := range []func(string) (os.FileInfo, error){os.Stat, os.Lstat} {
				info, err := stat(p)
				if err != nil {
					return false, err
				}
				if os.SameFile(dir, info) {
					return true, nil
				}
			}
			parent := filepath.Dir(p)
			if parent == p {
				break
			}
			p = parent
		}
	}
	return false, nil
}
