package runner

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsDirRootPath(t *testing.T) {
	result := isDir(".")
	if result != true {
		t.Errorf("expected '%t' but got '%t'", true, result)
	}
}

func TestIsDirMainFile(t *testing.T) {
	result := isDir("main.go")
	if result != false {
		t.Errorf("expected '%t' but got '%t'", true, result)
	}
}

func TestIsDirFileNot(t *testing.T) {
	result := isDir("main.go")
	if result != false {
		t.Errorf("expected '%t' but got '%t'", true, result)
	}
}

func TestExpandPathWithRelPath(t *testing.T) {
	tmp := filepath.Join("_testdata", "tmp")
	_, err := os.Create(tmp)
	defer os.Remove(tmp)
	if err != nil {
		t.Fatalf("Error creating temp directory for testing: %v", err)
	}

	expandedPath, _ := expandPath("_testdata/tmp")
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Error getting cwd: %v", err)
	}
	expected := filepath.Join(wd, tmp)
	// expandPath resolves symlinks, so resolve expected too
	if resolved, err := filepath.EvalSymlinks(expected); err == nil {
		expected = resolved
	}
	if expandedPath != expected {
		t.Errorf("expected %s got %s", expected, expandedPath)
	}
}

func TestExpandPathWithDot(t *testing.T) {
	path, _ := expandPath(".")
	wd, _ := os.Getwd()
	if path != wd {
		t.Errorf("expected '%s' but got '%s'", wd, path)
	}
}

func TestExpandPathWithHomePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("HOME-based tilde expansion is not reliable on Windows")
	}
	path := "~/.conf"
	result, err := expandPath(path)
	if err != nil {
		t.Errorf("expandPath returned an error: %v", err)
	}
	home := os.Getenv("HOME")
	want := filepath.Join(home, path[1:])
	if result != want {
		t.Errorf("expected '%s' but got '%s'", want, result)
	}
}

func TestExpandPathSymlinkError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ENOTDIR behavior differs on Windows")
	}
	// Create a regular file, then try to expand a path *inside* it.
	// filepath.EvalSymlinks will return ENOTDIR (not ErrNotExist), triggering
	// the "unexpected error" branch in expandPath.
	f, err := os.CreateTemp("", "expandpath-test-*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	f.Close()
	defer os.Remove(f.Name())

	_, err = expandPath(filepath.Join(f.Name(), "subpath"))
	if err == nil {
		t.Fatal("expected an error but got nil")
	}
}

func TestIsHiddenDirectory(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "hidden dir", path: "/tmp/.git", want: true},
		{name: "not hidden", path: "/tmp/project", want: false},
		{name: "parent dir", path: "..", want: false},
		{name: "single dot", path: ".", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isHiddenDirectory(tt.path))
		})
	}
}

func TestCleanPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "trim space", path: "  foo/bar  ", want: "foo/bar"},
		{name: "trim trailing slash", path: "foo/bar/", want: "foo/bar"},
		{name: "trim both", path: "  foo/bar/ ", want: "foo/bar"},
		{name: "empty", path: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, cleanPath(tt.path))
		})
	}
}

func TestIsSubPath(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	inside := filepath.Join(base, "a", "b")
	outside := filepath.Join(filepath.Dir(base), "outside")

	assert.True(t, isSubPath(base, base))
	assert.True(t, isSubPath(base, inside))
	assert.False(t, isSubPath(base, outside))
	assert.False(t, isSubPath("", inside))
	assert.False(t, isSubPath(base, ""))
}

func TestValidAndRemoveEvent(t *testing.T) {
	t.Parallel()

	assert.True(t, validEvent(fsnotify.Event{Op: fsnotify.Create}))
	assert.True(t, validEvent(fsnotify.Event{Op: fsnotify.Write}))
	assert.True(t, validEvent(fsnotify.Event{Op: fsnotify.Remove}))
	assert.True(t, validEvent(fsnotify.Event{Op: fsnotify.Rename}))

	assert.True(t, removeEvent(fsnotify.Event{Op: fsnotify.Remove}))
	assert.False(t, removeEvent(fsnotify.Event{Op: fsnotify.Write}))

	assert.True(t, renameOrRemoveEvent(fsnotify.Event{Op: fsnotify.Remove}))
	assert.True(t, renameOrRemoveEvent(fsnotify.Event{Op: fsnotify.Rename}))
	assert.False(t, renameOrRemoveEvent(fsnotify.Event{Op: fsnotify.Write}))
}

func TestCmdPath(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "go", cmdPath("go test ./..."))
	assert.Equal(t, "air", cmdPath("air"))
}

func TestWriteBuildErrorLogAppends(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	tmpDir := "tmp"
	logName := "build-errors.log"
	require.NoError(t, os.MkdirAll(filepath.Join(root, tmpDir), 0o755))

	e := &Engine{
		config: &Config{
			Root:   root,
			TmpDir: tmpDir,
			Build: cfgBuild{
				Log: logName,
			},
		},
	}

	require.NoError(t, e.writeBuildErrorLog("first\n"))
	require.NoError(t, e.writeBuildErrorLog("second\n"))

	content, err := os.ReadFile(filepath.Join(root, tmpDir, logName))
	require.NoError(t, err)
	assert.Equal(t, "first\nsecond\n", string(content))
}

func TestNormalizeIncludeDirOutsideRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	parent := filepath.Dir(root)
	external := filepath.Join(parent, "pkg")

	cfg := &Config{
		Root: root,
		Build: cfgBuild{
			IncludeDir: []string{"../pkg"},
		},
	}
	cfg.Build.normalizeIncludeDirs(cfg.Root)

	require.Empty(t, cfg.Build.includeDirAbs)
	require.Equal(t, []string{filepath.Clean(external)}, cfg.Build.extraIncludeDirs)

	engine := &Engine{config: cfg}
	isIn, walk := engine.checkIncludeDir(filepath.Join(root, "runner"))
	require.True(t, isIn)
	require.True(t, walk)
}

func TestCheckIncludeDirRestrictsWithinRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	runnerDir := filepath.Join(root, "runner")
	require.NoError(t, os.Mkdir(runnerDir, 0o755))
	otherDir := filepath.Join(root, "other")
	require.NoError(t, os.Mkdir(otherDir, 0o755))

	cfg := &Config{
		Root: root,
		Build: cfgBuild{
			IncludeDir: []string{"runner"},
		},
	}
	cfg.Build.normalizeIncludeDirs(cfg.Root)

	engine := &Engine{config: cfg}
	isIn, walk := engine.checkIncludeDir(runnerDir)
	require.True(t, isIn)
	require.True(t, walk)

	isIn, walk = engine.checkIncludeDir(otherDir)
	require.False(t, isIn)
	require.False(t, walk)
}

func TestFileChecksum(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                  string
		fileContents          []byte
		expectedChecksum      string
		expectedChecksumError string
	}{
		{
			name:                  "empty",
			fileContents:          []byte(``),
			expectedChecksum:      "",
			expectedChecksumError: "empty file, forcing rebuild without updating checksum",
		},
		{
			name:                  "simple",
			fileContents:          []byte(`foo`),
			expectedChecksum:      "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae",
			expectedChecksumError: "",
		},
		{
			name:                  "binary",
			fileContents:          []byte{0xF}, // invalid UTF-8 codepoint
			expectedChecksum:      "dc0e9c3658a1a3ed1ec94274d8b19925c93e1abb7ddba294923ad9bde30f8cb8",
			expectedChecksumError: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f, err := os.CreateTemp("", "")
			if err != nil {
				t.Fatalf("couldn't create temp file for test: %v", err)
			}

			defer func() {
				if err := f.Close(); err != nil {
					t.Errorf("error closing temp file: %v", err)
				}
				if err := os.Remove(f.Name()); err != nil {
					t.Errorf("error removing temp file: %v", err)
				}
			}()

			_, err = f.Write(test.fileContents)
			if err != nil {
				t.Fatalf("couldn't write to temp file for test: %v", err)
			}

			checksum, err := fileChecksum(f.Name())
			if err != nil && err.Error() != test.expectedChecksumError {
				t.Errorf("expected '%s' but got '%s'", test.expectedChecksumError, err.Error())
			}

			if checksum != test.expectedChecksum {
				t.Errorf("expected '%s' but got '%s'", test.expectedChecksum, checksum)
			}
		})
	}
}

// TestIsModifiedDuringTruncatingWrite reproduces air-verse/air#527.
//
// Generators that write with shell redirection (`cat > gen.go <<EOF`) truncate
// the file before the content is written, so a watcher event can arrive while
// the file is zero bytes. fileChecksum reports an error for an empty file and
// isModified turns any error into "the file changed", which silently defeats
// exclude_unchanged: air rebuilds, the build regenerates the file, and the
// loop never settles even though the generated content is identical each run.
func TestIsModifiedDuringTruncatingWrite(t *testing.T) {
	t.Parallel()

	const generated = "package main\n\nconst GeneratedValue = \"stable-output\"\n"

	newEngine := func(t *testing.T) *Engine {
		t.Helper()
		return &Engine{
			config:        &Config{},
			fileChecksums: &checksumMap{m: make(map[string]string)},
		}
	}

	t.Run("rewriting identical content in place is skipped", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "gen.go")
		require.NoError(t, os.WriteFile(path, []byte(generated), 0o644))

		e := newEngine(t)
		require.True(t, e.isModified(path), "first sighting of a file always counts as modified")

		// A generator that does not truncate leaves the checksum intact.
		require.NoError(t, os.WriteFile(path, []byte(generated), 0o644))
		require.False(t, e.isModified(path), "identical content must not trigger a rebuild")
	})

	t.Run("truncate then write identical content is not skipped", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "gen.go")
		require.NoError(t, os.WriteFile(path, []byte(generated), 0o644))

		e := newEngine(t)
		require.True(t, e.isModified(path), "first sighting of a file always counts as modified")
		require.False(t, e.isModified(path), "checksum cache should be primed")

		// Simulate `cat > gen.go <<EOF`: the shell truncates the file, then the
		// content is written by a separate process a moment later.
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o644)
		require.NoError(t, err)

		written := make(chan struct{})
		go func() {
			defer close(written)
			time.Sleep(30 * time.Millisecond)
			_, _ = f.WriteString(generated)
			_ = f.Close()
		}()

		// The watcher event for the truncation arrives here, while the file is
		// still empty. The content that eventually lands is byte-for-byte the
		// same as what is already cached, so this must not force a rebuild.
		modified := e.isModified(path)
		<-written

		require.Equal(t, generated, readFileString(t, path), "generator must produce identical content")
		require.False(t, modified, "a transient empty read must not defeat exclude_unchanged")
	})

	t.Run("file that stays empty still counts as modified", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "gen.go")
		require.NoError(t, os.WriteFile(path, []byte(generated), 0o644))

		e := newEngine(t)
		require.True(t, e.isModified(path), "first sighting of a file always counts as modified")
		require.False(t, e.isModified(path), "checksum cache should be primed")

		// Emptying a file is a real change, not a write in flight. Waiting out
		// the retry budget must not turn it into "unchanged".
		require.NoError(t, os.WriteFile(path, nil, 0o644))
		require.True(t, e.isModified(path), "a genuinely empty file must still trigger a rebuild")
	})
}

func TestSettledFileChecksum(t *testing.T) {
	t.Parallel()

	t.Run("returns errEmptyFile once the retry budget is spent", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "empty.go")
		require.NoError(t, os.WriteFile(path, nil, 0o644))

		start := time.Now()
		_, err := settledFileChecksum(path)
		elapsed := time.Since(start)

		require.ErrorIs(t, err, errEmptyFile)
		require.GreaterOrEqual(t, elapsed, emptyReadRetryDelay*emptyReadRetries,
			"should exhaust the retry budget before giving up")
	})

	t.Run("does not wait for a file that already has content", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "full.go")
		require.NoError(t, os.WriteFile(path, []byte("package main\n"), 0o644))

		start := time.Now()
		checksum, err := settledFileChecksum(path)

		require.NoError(t, err)
		require.NotEmpty(t, checksum)
		require.Less(t, time.Since(start), emptyReadRetryDelay, "non-empty reads must not sleep")
	})

	t.Run("propagates errors other than empty reads", func(t *testing.T) {
		t.Parallel()
		_, err := settledFileChecksum(filepath.Join(t.TempDir(), "missing.go"))
		require.Error(t, err)
		require.NotErrorIs(t, err, errEmptyFile)
	})
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

func TestChecksumMap(t *testing.T) {
	t.Parallel()
	m := &checksumMap{m: make(map[string]string, 3)}

	if !m.updateFileChecksum("foo.txt", "abcxyz") {
		t.Errorf("expected no entry for foo.txt, but had one")
	}

	if m.updateFileChecksum("foo.txt", "abcxyz") {
		t.Errorf("expected matching entry for foo.txt")
	}

	if !m.updateFileChecksum("foo.txt", "123456") {
		t.Errorf("expected matching entry for foo.txt")
	}

	if !m.updateFileChecksum("bar.txt", "123456") {
		t.Errorf("expected no entry for bar.txt, but had one")
	}
}

func TestAdaptToVariousPlatforms(t *testing.T) {
	t.Parallel()
	config := &Config{
		Build: cfgBuild{
			CfgBuildCommon: CfgBuildCommon{
				Bin: "tmp\\main.exe  -dev",
			},
		},
	}
	adaptToVariousPlatforms(config)
	if config.Build.Bin != "tmp\\main.exe  -dev" {
		t.Errorf("expected '%s' but got '%s'", "tmp\\main.exe  -dev", config.Build.Bin)
	}
}

func Test_killCmd_SendInterrupt_false(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}

	_, b, _, _ := runtime.Caller(0)

	// Root folder of this project
	dir := filepath.Dir(b)
	err := os.Chdir(dir)
	if err != nil {
		t.Fatalf("couldn't change directory: %v", err)
	}

	// clean file before test
	os.Remove("pid")
	defer os.Remove("pid")
	e := Engine{
		config: &Config{
			Build: cfgBuild{
				SendInterrupt: false,
			},
		},
	}
	startChan := make(chan struct {
		pid int
		cmd *exec.Cmd
	})
	go func() {
		cmd, err := e.startCmd("sh _testdata/run-many-processes.sh")
		if err != nil {
			t.Errorf("failed to start command: %v", err)
			return
		}
		pid := cmd.Process.Pid
		t.Logf("process pid is %v", pid)
		startChan <- struct {
			pid int
			cmd *exec.Cmd
		}{pid: pid, cmd: cmd}
		if err := cmd.Wait(); err != nil {
			t.Logf("failed to wait command: %v", err)
		}
		t.Logf("wait finished")
	}()
	resp := <-startChan
	t.Logf("process started. checking pid %v", resp.pid)
	time.Sleep(2 * time.Second)
	t.Logf("%v", resp.cmd.Process.Pid)
	pid, _ := e.killCmd(resp.cmd)
	t.Logf("%v was been killed", pid)
	// check processes were being killed
	// read pids from file
	bytesRead, err := os.ReadFile("pid")
	require.NoError(t, err)
	lines := strings.Split(string(bytesRead), "\n")
	for _, line := range lines {
		_, err := strconv.Atoi(line)
		if err != nil {
			t.Logf("failed to convert str to int %v", err)
			continue
		}
		_, err = exec.Command("ps", "-p", line, "-o", "comm= ").Output()
		if err == nil {
			t.Fatalf("process should be killed %v", line)
		}
	}
}

func Test_killCmd_KillsDetachedChildren(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires /proc")
	}

	_, b, _, _ := runtime.Caller(0)
	dir := filepath.Dir(b)
	err := os.Chdir(dir)
	if err != nil {
		t.Fatalf("couldn't change directory: %v", err)
	}

	_ = os.Remove("pid")
	defer os.Remove("pid")

	e := Engine{
		config: &Config{
			Build: cfgBuild{
				SendInterrupt: false,
			},
		},
	}

	startChan := make(chan *exec.Cmd)
	go func() {
		cmd, err := e.startCmd("sh _testdata/run-detached-process.sh")
		if err != nil {
			t.Errorf("failed to start command: %v", err)
			return
		}
		startChan <- cmd
		if err := cmd.Wait(); err != nil {
			t.Logf("failed to wait command: %v", err)
		}
	}()

	cmd := <-startChan
	time.Sleep(2 * time.Second)

	if _, err := e.killCmd(cmd); err != nil {
		t.Fatalf("failed to kill command: %v", err)
	}

	bytesRead, err := os.ReadFile("pid")
	require.NoError(t, err)
	lines := strings.Split(string(bytesRead), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if _, err := strconv.Atoi(line); err != nil {
			t.Logf("failed to convert str to int %v", err)
			continue
		}
		_, err = exec.Command("ps", "-p", line, "-o", "comm= ").Output()
		if err == nil {
			t.Fatalf("process should be killed %v", line)
		}
	}
}

func TestGetStructureFieldTagMap(t *testing.T) {
	t.Parallel()
	c := Config{}
	tagMap := flatConfig(c)
	assert.NotEmpty(t, tagMap)
	for _, i2 := range tagMap {
		fmt.Printf("%v\n", i2.fieldPath)
	}
}

func TestSetStructValue(t *testing.T) {
	t.Parallel()
	c := Config{}
	v := reflect.ValueOf(&c)
	require.NoError(t, setValue2Struct(v, "TmpDir", "asdasd"))
	assert.Equal(t, "asdasd", c.TmpDir)
}

func TestNestStructValue(t *testing.T) {
	t.Parallel()
	c := Config{}
	v := reflect.ValueOf(&c)
	require.NoError(t, setValue2Struct(v, "Build.Cmd", "asdasd"))
	assert.Equal(t, "asdasd", c.Build.Cmd)
}

func TestNestStructArrayValue(t *testing.T) {
	t.Parallel()
	c := Config{}
	v := reflect.ValueOf(&c)
	require.NoError(t, setValue2Struct(v, "Build.ExcludeDir", "dir1,dir2"))
	assert.Equal(t, []string{"dir1", "dir2"}, c.Build.ExcludeDir)
}

func TestNestStructArrayValueOverride(t *testing.T) {
	t.Parallel()
	c := Config{
		Build: cfgBuild{
			ExcludeDir: []string{"default1", "default2"},
		},
	}
	v := reflect.ValueOf(&c)
	require.NoError(t, setValue2Struct(v, "Build.ExcludeDir", "dir1,dir2"))
	assert.Equal(t, []string{"dir1", "dir2"}, c.Build.ExcludeDir)
}

func TestSetValue2StructUnsupportedField(t *testing.T) {
	t.Parallel()
	target := struct {
		Count *int
		Ratio float64
	}{}
	v := reflect.ValueOf(&target).Elem()
	require.NoError(t, setValue2Struct(v, "", "1"))
	require.EqualError(t, setValue2Struct(v, "Count", "1"), "unsupported pointer type int")
	require.EqualError(t, setValue2Struct(v, "Ratio", "1"), "unsupported type float64")
	assert.Nil(t, target.Count)
	assert.Zero(t, target.Ratio)
}

func TestCheckIncludeFile(t *testing.T) {
	t.Parallel()
	e := Engine{
		config: &Config{
			Build: cfgBuild{
				IncludeFile: []string{"main.go"},
			},
		},
	}
	assert.True(t, e.checkIncludeFile("main.go"))
	assert.False(t, e.checkIncludeFile("no.go"))
	assert.False(t, e.checkIncludeFile("."))
}

func TestPreprocessCleansPathEntries(t *testing.T) {
	tmpDir := t.TempDir()

	cfg := defaultConfig()
	cfg.Root = tmpDir
	cfg.Build.ExcludeDir = []string{"./vendor", "web//node_modules", "assets/", ""}
	cfg.Build.ExcludeFile = []string{"./skip.go"}
	cfg.Build.IncludeFile = []string{"./Makefile"}
	cfg.Build.Rules = []cfgRule{{Name: "gen", Cmd: "true", IncludeFile: []string{"./api.yaml"}}}
	require.NoError(t, cfg.preprocess(nil))
	// preprocess resolves symlinks in Root (on macOS /var -> /private/var).
	root := cfg.Root

	engine, err := NewEngineWithConfig(&cfg, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.watcher.Close() })

	assert.True(t, engine.isExcludeDir(filepath.Join(root, "vendor")))
	assert.True(t, engine.isExcludeDir(filepath.Join(root, "web", "node_modules")))
	assert.True(t, engine.isExcludeDir(filepath.Join(root, "assets")))
	assert.False(t, engine.isExcludeDir(root), "an empty entry must not exclude the root")
	assert.True(t, engine.isExcludeFile(filepath.Join(root, "skip.go")))
	assert.True(t, engine.checkIncludeFile(filepath.Join(root, "Makefile")))
	assert.Equal(t, 0, engine.matchRuleIndex(filepath.Join(root, "api.yaml")))
}

func TestPreprocessNormalizesIncludeExt(t *testing.T) {
	cfg := defaultConfig()
	cfg.Root = t.TempDir()
	cfg.Build.IncludeExt = []string{".go", " .html ", "css"}
	cfg.Build.Rules = []cfgRule{{Name: "gen", Cmd: "true", IncludeExt: []string{".yaml", "*"}}}
	require.NoError(t, cfg.preprocess(nil))
	root := cfg.Root

	assert.Equal(t, []string{"go", "html", "css"}, cfg.Build.IncludeExt)
	assert.Equal(t, []string{"yaml", "*"}, cfg.Build.Rules[0].IncludeExt)

	e := &Engine{config: &cfg}
	assert.True(t, e.isIncludeExt(filepath.Join(root, "main.go")))
	assert.True(t, e.isIncludeExt(filepath.Join(root, "index.html")))
	assert.False(t, e.isIncludeExt(filepath.Join(root, "main.js")))
	assert.Equal(t, 0, e.matchRuleIndex(filepath.Join(root, "api.yaml")))
}

func TestIsIncludeExt(t *testing.T) {
	e := Engine{
		config: &Config{
			Build: cfgBuild{
				IncludeExt: []string{"go", "html"},
			},
		},
	}
	assert.True(t, e.isIncludeExt("main.go"))
	assert.True(t, e.isIncludeExt("/path/to/file.html"))
	assert.False(t, e.isIncludeExt("main.js"))
	assert.False(t, e.isIncludeExt("file"))
	// Extensions are matched case-insensitively, as on case-insensitive
	// filesystems a template may well be named index.HTML.
	assert.True(t, e.isIncludeExt("index.HTML"))
	assert.True(t, e.isIncludeExt("main.Go"))

	ruleEngine := Engine{
		config: &Config{
			Build: cfgBuild{
				Rules: []cfgRule{{IncludeExt: []string{"yaml"}}},
			},
		},
	}
	assert.Equal(t, 0, ruleEngine.matchRuleIndex("api.YAML"))
	assert.Equal(t, -1, ruleEngine.matchRuleIndex("api.json"))
}

func TestIsIncludeExtWildcard(t *testing.T) {
	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "tmp", "main")

	e := Engine{
		config: &Config{
			Root: tmpDir,
			Build: cfgBuild{
				CfgBuildCommon: CfgBuildCommon{
					Entrypoint: entrypoint{binPath},
				},
				IncludeExt: []string{"*"},
			},
		},
	}
	// Wildcard should match all file extensions
	assert.True(t, e.isIncludeExt("main.go"))
	assert.True(t, e.isIncludeExt("/path/to/file.html"))
	assert.True(t, e.isIncludeExt("main.js"))
	assert.True(t, e.isIncludeExt("file.css"))
	assert.True(t, e.isIncludeExt("file"))           // files without extension
	assert.True(t, e.isIncludeExt("/path/noext"))    // files without extension
	assert.False(t, e.isIncludeExt(binPath))         // binary file should be excluded
	assert.True(t, e.isIncludeExt("some/other/bin")) // other files without extension are ok
}

func TestIsIncludeExtWildcardWithSpaces(t *testing.T) {
	e := Engine{
		config: &Config{
			Build: cfgBuild{
				CfgBuildCommon: CfgBuildCommon{
					Entrypoint: entrypoint{"/tmp/main"},
				},
				IncludeExt: []string{" * "},
			},
		},
	}
	// Wildcard with spaces should still work
	assert.True(t, e.isIncludeExt("main.go"))
	assert.True(t, e.isIncludeExt("file.html"))
}

func TestIsBinPath(t *testing.T) {
	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "tmp", "main")

	e := Engine{
		config: &Config{
			Root: tmpDir,
			Build: cfgBuild{
				CfgBuildCommon: CfgBuildCommon{
					Entrypoint: entrypoint{binPath},
				},
			},
		},
	}

	// Test matching path returns true
	assert.True(t, e.isBinPath(binPath))
	// Test non-matching paths return false
	assert.False(t, e.isBinPath(filepath.Join(tmpDir, "other", "file")))
	assert.False(t, e.isBinPath("unrelated.go"))
}

func TestIsBinPathEmptyBinPath(t *testing.T) {
	// Test when binPath is empty (no entrypoint configured)
	e := Engine{
		config: &Config{
			Build: cfgBuild{
				CfgBuildCommon: CfgBuildCommon{
					Entrypoint: entrypoint{}, // empty entrypoint
				},
			},
		},
	}

	// Should return false when binPath is empty
	assert.False(t, e.isBinPath("/some/path"))
	assert.False(t, e.isBinPath("main.go"))
}

func TestJoinPathRelative(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("test")

	if err != nil {
		t.Fatalf("couldn't get absolute path for testing: %v", err)
	}

	result := joinPath(root, "x")

	assert.Equal(t, result, filepath.Join(root, "x"))
}

func TestJoinPathAbsolute(t *testing.T) {
	root, err := filepath.Abs("test")

	if err != nil {
		t.Fatalf("couldn't get absolute path for testing: %v", err)
	}

	path, err := filepath.Abs("x")

	if err != nil {
		t.Fatalf("couldn't get absolute path for testing: %v", err)
	}

	result := joinPath(root, path)

	assert.Equal(t, result, path)
}

func TestFormatPath(t *testing.T) {
	t.Parallel()
	type testCase struct {
		name     string
		path     string
		expected string
	}

	runTests := func(t *testing.T, tests []testCase) {
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				result := formatPath(tt.path)
				if result != tt.expected {
					t.Errorf("formatPath(%q) = %q, want %q", tt.path, result, tt.expected)
				}
			})
		}
	}

	t.Run("PathPlatformSpecific", func(t *testing.T) {
		if runtime.GOOS == PlatformWindows {
			// Windows-specific tests
			tests := []testCase{
				{
					name:     "Windows style absolute path with spaces",
					path:     `C:\My Documents\My Project\tmp\app.exe`,
					expected: `& "C:\My Documents\My Project\tmp\app.exe"`,
				},
				{
					name:     "Windows style relative path with spaces",
					path:     `My Project\tmp\app.exe`,
					expected: `My Project\tmp\app.exe`,
				},
				{
					name:     "Windows style absolute path without spaces",
					path:     `C:\Documents\Project\tmp\app.exe`,
					expected: `C:\Documents\Project\tmp\app.exe`,
				},
			}
			runTests(t, tests)
		} else {
			// Unix-specific tests
			tests := []testCase{
				{
					name:     "Unix style absolute path with spaces",
					path:     `/usr/local/my project/tmp/main`,
					expected: `"/usr/local/my project/tmp/main"`,
				},
				{
					name:     "Unix style relative path with spaces",
					path:     "./my project/tmp/main",
					expected: "./my project/tmp/main",
				},
				{
					name:     "Unix style absolute path without spaces",
					path:     `/usr/local/project/tmp/main`,
					expected: `/usr/local/project/tmp/main`,
				},
			}
			runTests(t, tests)
		}
	})

	t.Run("CommonCases", func(t *testing.T) {
		tests := []testCase{
			{
				name:     "Empty path",
				path:     "",
				expected: "",
			},
			{
				name:     "Simple path",
				path:     "main.go",
				expected: "main.go",
			},
			{
				name:     "TestShouldIncludeIncludedFile",
				path:     "sh main.sh",
				expected: "sh main.sh",
			},
		}
		runTests(t, tests)
	})
}

// startCmdWithSIGINTTrap starts a shell that runs action on SIGINT and returns once the trap is
// installed. A fixed sleep is not enough: on a busy machine SIGINT can arrive before the trap.
func startCmdWithSIGINTTrap(t *testing.T, e *Engine, action string) *exec.Cmd {
	t.Helper()

	ready := filepath.Join(t.TempDir(), "ready")
	t.Setenv("AIR_TEST_READY", ready)

	// Use short sleeps because the shell runs the trap only after its foreground child exits.
	cmd, err := e.startCmd(fmt.Sprintf(
		`sh -c 'trap "%s" INT; : > "$AIR_TEST_READY"; while :; do sleep 0.05; done'`, action))
	require.NoError(t, err, "failed to start command")

	err = waitForCondition(t, 10*time.Second, func() bool {
		_, statErr := os.Stat(ready)
		return statErr == nil
	}, "SIGINT trap to be installed")
	if err != nil {
		_ = killProcessTree(cmd.Process.Pid)
		_ = cmd.Wait()
	}
	require.NoError(t, err)
	return cmd
}

// Test_killCmd_SendInterrupt_FastGracefulExit is a regression test for issue #671.
// It verifies that when a process exits quickly after receiving SIGINT, Air detects
// this and returns immediately instead of waiting the full kill_delay.
//
// This optimization was implemented in commit 4d26204 (2024-11-01) by Isak Styf.
// Before the fix, Air would always sleep for the full kill_delay (wasting time).
// After the fix, Air uses goroutines to detect process exit and returns early.
//
// Related: https://github.com/air-verse/air/issues/671
func Test_killCmd_SendInterrupt_FastGracefulExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("send_interrupt not supported on windows")
	}

	e := Engine{
		config: &Config{
			Build: cfgBuild{
				SendInterrupt: true,
				KillDelay:     2 * time.Second, // Set high to make the waste observable
			},
		},
	}

	// Process that exits immediately on SIGINT
	// trap "exit 0" INT means: exit cleanly when receiving SIGINT
	cmd := startCmdWithSIGINTTrap(t, &e, "exit 0")

	start := time.Now()
	pid, err := e.killCmd(cmd)
	elapsed := time.Since(start)

	require.NoError(t, err, "killCmd should succeed")
	assert.Positive(t, pid, "should return valid pid")

	// Core assertion: should complete in much less than 2 seconds
	// Process exits immediately on SIGINT, so should finish in <500ms
	// With the fix (commit 4d26204), this should PASS
	// Without the fix, this would FAIL (would take 2+ seconds)
	assert.Less(t, elapsed, 500*time.Millisecond,
		"killCmd should return quickly when process exits gracefully on SIGINT, "+
			"but took %v (expected < 500ms). Regression of issue #671!",
		elapsed)

	t.Logf("✅ PASS: Process exited gracefully in %v (kill_delay was 2s, saved ~%.1fs)",
		elapsed, 2.0-elapsed.Seconds())
}

// Test_killCmd_SendInterrupt_IgnoresSIGINT is a regression test for issue #671.
// It verifies that processes which ignore SIGINT are still killed with SIGKILL
// after kill_delay. This ensures the optimization (commit 4d26204) doesn't break
// the fallback behavior for misbehaving processes.
//
// Related: https://github.com/air-verse/air/issues/671
func Test_killCmd_SendInterrupt_IgnoresSIGINT(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("send_interrupt not supported on windows")
	}

	e := Engine{
		config: &Config{
			Build: cfgBuild{
				SendInterrupt: true,
				KillDelay:     500 * time.Millisecond,
			},
		},
	}

	// Process that ignores SIGINT
	// trap "" INT means: ignore SIGINT signal
	cmd := startCmdWithSIGINTTrap(t, &e, "")

	start := time.Now()
	pid, err := e.killCmd(cmd)
	elapsed := time.Since(start)

	require.NoError(t, err, "killCmd should succeed")
	assert.Positive(t, pid, "should return valid pid")

	// Should wait at least kill_delay before sending SIGKILL
	assert.GreaterOrEqual(t, elapsed, 500*time.Millisecond,
		"killCmd should wait at least kill_delay when process ignores SIGINT")

	// But should not wait too long after SIGKILL
	assert.Less(t, elapsed, 1*time.Second,
		"killCmd should not wait too long after sending SIGKILL, "+
			"but took %v", elapsed)

	t.Logf("✅ PASS: Process ignored SIGINT, killed with SIGKILL after %v (expected behavior)", elapsed)
}

// Test_killCmd_SendInterrupt_SlowGracefulExit is a regression test for issue #671.
// It verifies that when a process takes some time to clean up after receiving
// SIGINT but still exits within kill_delay, Air returns as soon as the process exits
// (not waiting the full kill_delay).
//
// This optimization was implemented in commit 4d26204 (2024-11-01).
// Related: https://github.com/air-verse/air/issues/671
func Test_killCmd_SendInterrupt_SlowGracefulExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("send_interrupt not supported on windows")
	}

	e := Engine{
		config: &Config{
			Build: cfgBuild{
				SendInterrupt: true,
				KillDelay:     1 * time.Second,
			},
		},
	}

	// Process that takes 300ms to exit after SIGINT (simulating cleanup)
	// trap "sleep 0.3; exit 0" INT means: when SIGINT received, sleep 300ms then exit
	cmd := startCmdWithSIGINTTrap(t, &e, "sleep 0.3; exit 0")

	start := time.Now()
	pid, err := e.killCmd(cmd)
	elapsed := time.Since(start)

	require.NoError(t, err, "killCmd should succeed")
	assert.Positive(t, pid, "should return valid pid")

	// Should wait at least for the process cleanup time (~300ms)
	assert.Greater(t, elapsed, 250*time.Millisecond,
		"should wait at least for process cleanup time (~300ms)")

	// Should return shortly after process exits (~300-500ms)
	// With the fix (commit 4d26204), this should PASS
	// Without the fix, this would FAIL (would take 1+ seconds)
	assert.Less(t, elapsed, 600*time.Millisecond,
		"killCmd should return soon after process exits, "+
			"but took %v (expected ~300-500ms). Regression of issue #671!",
		elapsed)

	t.Logf("✅ PASS: Process exited gracefully in %v after cleanup (kill_delay was 1s, saved ~%.1fs)",
		elapsed, 1.0-elapsed.Seconds())
}

// Regression test for https://github.com/air-verse/air/issues/894
// Child process must inherit stdout/stderr so ANSI color codes pass through
// and TTY detection (isatty) works correctly.
func TestStartCmdPreservesColorOutput(t *testing.T) {
	chdir(t, "_testdata")

	origStdout := os.Stdout
	origStderr := os.Stderr
	captureOutR, captureOutW, err := os.Pipe()
	require.NoError(t, err)
	captureErrR, captureErrW, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = captureOutW
	os.Stderr = captureErrW
	t.Cleanup(func() {
		os.Stdout = origStdout
		os.Stderr = origStderr
		captureOutR.Close()
		captureOutW.Close()
		captureErrR.Close()
		captureErrW.Close()
	})

	cfg := &Config{Build: cfgBuild{}}
	e := Engine{config: cfg, logger: newLogger(cfg)}

	var colorCmd string
	if runtime.GOOS == "windows" {
		colorCmd = `$e=[char]0x1b; [Console]::Out.Write("${e}[31mhello${e}[0m"); [Console]::Error.Write("${e}[32mworld${e}[0m")`
	} else {
		colorCmd = `printf '\033[31mhello\033[0m'; printf '\033[32mworld\033[0m' >&2`
	}

	cmd, err := e.startCmd(colorCmd)
	require.NoError(t, err)
	_ = cmd.Wait()

	captureOutW.Close()
	captureErrW.Close()
	stdoutData, _ := io.ReadAll(captureOutR)
	stderrData, _ := io.ReadAll(captureErrR)

	assert.Contains(t, string(stdoutData), "\033[31m",
		"child process stdout should preserve ANSI escape codes for color output")
	assert.Contains(t, string(stderrData), "\033[32m",
		"child process stderr should preserve ANSI escape codes for color output")
}

func TestIsDangerousRoot(t *testing.T) {
	t.Parallel()

	homeDir, err := os.UserHomeDir()
	require.NoError(t, err, "failed to get user home directory")

	var tests []struct {
		name        string
		path        string
		isDangerous bool
		description string
	}

	if runtime.GOOS == "windows" {
		driveRoot := filepath.VolumeName(homeDir) + string(filepath.Separator)
		tests = []struct {
			name        string
			path        string
			isDangerous bool
			description string
		}{
			{
				name:        "drive root directory",
				path:        driveRoot,
				isDangerous: true,
				description: fmt.Sprintf("root directory (%s)", driveRoot),
			},
			{
				name:        "user home directory",
				path:        homeDir,
				isDangerous: true,
				description: "home directory (~)",
			},
			{
				name:        "normal project directory",
				path:        filepath.Join(homeDir, "work", "myapp"),
				isDangerous: false,
				description: "",
			},
			{
				name:        "current directory in project",
				path:        ".",
				isDangerous: false,
				description: "",
			},
			{
				name:        "subdirectory of home",
				path:        filepath.Join(homeDir, "projects", "myapp"),
				isDangerous: false,
				description: "",
			},
		}
	} else {
		tests = []struct {
			name        string
			path        string
			isDangerous bool
			description string
		}{
			{
				name:        "root directory",
				path:        "/",
				isDangerous: true,
				description: "root directory (/)",
			},
			{
				name:        "root user home",
				path:        "/root",
				isDangerous: true,
				description: "/root directory",
			},
			{
				name:        "user home directory",
				path:        homeDir,
				isDangerous: true,
				description: "home directory (~)",
			},
			{
				name:        "normal project directory",
				path:        "/home/user/myproject",
				isDangerous: false,
				description: "",
			},
			{
				name:        "tmp directory",
				path:        "/tmp/test-project",
				isDangerous: false,
				description: "",
			},
			{
				name:        "current directory in project",
				path:        ".",
				isDangerous: false,
				description: "",
			},
			{
				name:        "subdirectory of home",
				path:        filepath.Join(homeDir, "projects", "myapp"),
				isDangerous: false,
				description: "",
			},
		}
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isDangerous, desc := isDangerousRoot(tt.path)
			assert.Equal(t, tt.isDangerous, isDangerous, "isDangerous mismatch for path %s", tt.path)
			if tt.isDangerous {
				assert.Equal(t, tt.description, desc, "description mismatch for path %s", tt.path)
			}
		})
	}
}

func TestIsDangerousRootHomeIsSymlink(t *testing.T) {
	realHome := t.TempDir()
	// Temp directories on some OSs (like macOS) are themselves symlinks.
	realHome, err := filepath.EvalSymlinks(realHome)
	require.NoError(t, err)

	linkHome := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	tests := []struct {
		name string
		home string
		path string
	}{
		{name: "home is a symlink", home: linkHome, path: realHome},
		{name: "root is a symlink to home", home: realHome, path: linkHome},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", tt.home)
			t.Setenv("USERPROFILE", tt.home)

			isDangerous, desc := isDangerousRoot(tt.path)
			assert.True(t, isDangerous, "expected %s to be detected as home %s", tt.path, tt.home)
			assert.Equal(t, "home directory (~)", desc)

			isDangerous, _ = isDangerousRoot(filepath.Join(tt.path, "project"))
			assert.False(t, isDangerous)
		})
	}
}

func TestIsDangerousRootSymlinkToFilesystemRoot(t *testing.T) {
	tmpDir := t.TempDir()
	root := filepath.VolumeName(tmpDir) + string(filepath.Separator)
	link := filepath.Join(tmpDir, "root")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	isDangerous, desc := isDangerousRoot(link)
	assert.True(t, isDangerous)
	assert.Equal(t, fmt.Sprintf("root directory (%s)", root), desc)
}

func TestEqualPath(t *testing.T) {
	assert.True(t, equalPath("/home/user", "/home/user", false))
	assert.False(t, equalPath("/home/User", "/home/user", false))
	assert.True(t, equalPath(`C:\Users\Alice`, `c:\users\alice`, true))
	assert.False(t, equalPath(`C:\Users\Alice`, `C:\Users\Bob`, true))
}

func TestIsDangerousRootCaseInsensitiveHomeWindows(t *testing.T) {
	if runtime.GOOS != PlatformWindows {
		t.Skip("case-insensitive home matching is Windows-specific")
	}

	fakeHome := filepath.Join(t.TempDir(), "MixedCaseHome")
	t.Setenv("USERPROFILE", fakeHome)

	for _, variant := range []string{strings.ToLower(fakeHome), strings.ToUpper(fakeHome)} {
		isDangerous, desc := isDangerousRoot(variant)
		assert.True(t, isDangerous, "expected %s to match home %s", variant, fakeHome)
		assert.Equal(t, "home directory (~)", desc)
	}

	isDangerous, _ := isDangerousRoot(filepath.Join(strings.ToLower(fakeHome), "project"))
	assert.False(t, isDangerous)
}

// Regression test for https://github.com/air-verse/air/issues/531. Makes sure
// that if the project's root directory is a symlink, it will be correctly
// expanded.
func TestExpandPathRootDirectoryIsSymlink(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()

	// Temp directories on some OSs (like macOS) are themselves symlinks.
	// We need the fully resolved base directory to correctly construct our expected path.
	realTempDir, err := filepath.EvalSymlinks(tempDir)
	if err != nil {
		t.Fatalf("Failed to resolve real temp dir: %v", err)
	}

	fooBarDir := filepath.Join(realTempDir, "foo", "bar")
	if err := os.MkdirAll(fooBarDir, 0755); err != nil {
		t.Fatalf("Failed to create nested directories: %v", err)
	}

	// Create a file <realTempDir>/foo/bar/baz
	bazFile := filepath.Join(fooBarDir, "baz")
	if err := os.WriteFile(bazFile, []byte("dummy content"), 0644); err != nil {
		t.Fatalf("Failed to create regular file baz: %v", err)
	}

	// Symlink <realTempDir>/bar -> <realTempDir>/foo/bar
	symlinkDir := filepath.Join(realTempDir, "bar")
	if err := os.Symlink(fooBarDir, symlinkDir); err != nil {
		t.Fatalf("Failed to create symlink: %v", err)
	}

	// The expected fully resolved absolute path is the real file location
	expectedPath := bazFile

	// Test expandPath by passing the absolute path via the symlink
	// This removes the need to pretend our CWD is inside the symlink.
	targetPath := filepath.Join(symlinkDir, "baz")

	gotPath, err := expandPath(targetPath)
	if err != nil {
		t.Fatalf("expandPath returned an unexpected error: %v", err)
	}

	if gotPath != expectedPath {
		t.Errorf("expandPath failed to correctly resolve the symlinked directory.\nGot:  %s\nWant: %s", gotPath, expectedPath)
	}
}

func TestTailBuffer(t *testing.T) {
	t.Run("keeps everything under the cap", func(t *testing.T) {
		var buf tailBuffer
		n, err := buf.Write([]byte("hello world"))
		require.NoError(t, err)
		assert.Equal(t, 11, n)
		assert.Equal(t, "hello world", buf.String())
	})

	t.Run("keeps exactly the cap", func(t *testing.T) {
		var buf tailBuffer
		payload := strings.Repeat("a", maxCapturedOutputSize)
		_, err := buf.Write([]byte(payload))
		require.NoError(t, err)
		assert.Equal(t, payload, buf.String())
	})

	t.Run("drops the head when a single write exceeds the cap", func(t *testing.T) {
		var buf tailBuffer
		payload := strings.Repeat("a", maxCapturedOutputSize) + "TAIL"
		_, err := buf.Write([]byte(payload))
		require.NoError(t, err)
		expectedTail := strings.Repeat("a", maxCapturedOutputSize-len("TAIL")) + "TAIL"
		got := buf.String()
		assert.Len(t, got, maxCapturedOutputSize)
		assert.Equal(t, expectedTail, got)
	})

	t.Run("drops the oldest bytes across incremental writes", func(t *testing.T) {
		var buf tailBuffer
		_, err := buf.Write([]byte("123456"))
		require.NoError(t, err)
		_, err = buf.Write([]byte(strings.Repeat("x", maxCapturedOutputSize)))
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat("x", maxCapturedOutputSize), buf.String())
	})

	t.Run("stays bounded under concurrent writers", func(t *testing.T) {
		var buf tailBuffer
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 100; j++ {
					_, _ = buf.Write([]byte("0123456789abcdef"))
				}
			}()
		}
		wg.Wait()
		assert.LessOrEqual(t, len(buf.String()), maxCapturedOutputSize)
	})
}

func TestQuoteShellArg(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		arg     string
		posix   string
		windows string
	}{
		{name: "plain", arg: "plain", posix: `'plain'`, windows: `'plain'`},
		{name: "space", arg: "hello world", posix: `'hello world'`, windows: `'hello world'`},
		{name: "variable", arg: "$HOME", posix: `'$HOME'`, windows: `'$HOME'`},
		{name: "single quote", arg: "it's", posix: `'it'\''s'`, windows: `'it''s'`},
		{name: "empty", arg: "", posix: `''`, windows: `''`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.posix, quoteShellArgForOS(tt.arg, "linux"))
			assert.Equal(t, tt.windows, quoteShellArgForOS(tt.arg, PlatformWindows))
		})
	}
}

func TestEntrypointCommandQuotesArguments(t *testing.T) {
	if runtime.GOOS == PlatformWindows {
		t.Skip("formatPath differs on Windows")
	}

	got := entrypointCommand("/tmp/my app/main", "--name", "hello world", "$HOME", "it's")
	assert.Equal(t, `"/tmp/my app/main" '--name' 'hello world' '$HOME' 'it'\''s'`, got)
}
