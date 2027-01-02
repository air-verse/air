package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/air-verse/air/runner"
)

var (
	cfgPath     string
	debugMode   bool
	showVersion bool
	cmdArgs     map[string]runner.TomlInfo
)

func helpMessage() {
	out := flag.CommandLine.Output()
	fmt.Fprintf(out, "Usage of %s:\n\n", os.Args[0])
	fmt.Fprintf(out, "If no command is provided %s will start the runner with the provided flags\n\n", os.Args[0])
	fmt.Fprintln(out, "Commands:")
	fmt.Fprint(out, "  init	creates a .air.toml file with default settings to the current directory\n\n")

	fmt.Fprintln(out, "Flags:")
	flag.PrintDefaults()
}

func init() {
	parseFlag(os.Args[1:])
}

func parseFlag(args []string) {
	flag.Usage = helpMessage
	flag.StringVar(&cfgPath, "c", "", "config path")
	flag.BoolVar(&debugMode, "d", false, "debug mode")
	flag.BoolVar(&showVersion, "v", false, "show version")
	cmd := flag.CommandLine
	cmdArgs = runner.ParseConfigFlag(cmd)
	cmd.Func("color", "colored output: auto (default), always, never", func(mode string) error {
		return cmd.Set("color.mode", mode)
	})
	// CommandLine exits on a parse error, so Parse never returns one.
	_ = flag.CommandLine.Parse(args)
}

type versionInfo struct {
	airVersion string
	goVersion  string
}

func GetVersionInfo() versionInfo { //revive:disable:unexported-return
	v := versionInfo{
		airVersion: airVersion,
		goVersion:  goVersion,
	}
	if v.goVersion == "" {
		v.goVersion = runtime.Version()
	}
	if v.airVersion == "" {
		v.airVersion = "(unknown)"
		if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
			v.airVersion = info.Main.Version
		}
	}
	return v
}

func defaultSplashText() string {
	versionInfo := GetVersionInfo()
	return fmt.Sprintf(`
  __    _   ___  
 / /\  | | | |_) 
/_/--\ |_| |_| \_ 
%s, built with Go %s

`, versionInfo.airVersion, versionInfo.goVersion)
}

func versionLineText() string {
	versionInfo := GetVersionInfo()
	return fmt.Sprintf("air %s, built with Go %s\n", versionInfo.airVersion, versionInfo.goVersion)
}

func startupBannerText(cfg *runner.Config) string {
	if cfg == nil || cfg.Misc.StartupBanner == nil {
		return defaultSplashText()
	}
	return *cfg.Misc.StartupBanner
}

func printStartupBanner(cfg *runner.Config, respectSilent bool) {
	if cfg != nil && respectSilent && cfg.Log.Silent {
		return
	}
	banner := startupBannerText(cfg)
	if banner == "" {
		return
	}
	fmt.Fprint(os.Stderr, banner)
	if !strings.HasSuffix(banner, "\n") {
		fmt.Fprintln(os.Stderr)
	}
}

func printVersionOutput(cfg *runner.Config) {
	if cfg == nil || cfg.Misc.StartupBanner == nil {
		fmt.Fprint(os.Stdout, defaultSplashText())
		return
	}

	banner := *cfg.Misc.StartupBanner
	if banner != "" {
		fmt.Fprint(os.Stdout, banner)
		if !strings.HasSuffix(banner, "\n") {
			fmt.Fprintln(os.Stdout)
		}
	}

	fmt.Fprint(os.Stdout, versionLineText())
}

func main() {
	// -color and --color.mode set the same flag, so this is the last one passed.
	switch mode := flag.Lookup("color.mode").Value.String(); mode {
	case "always", "never", "auto", "":
	default:
		log.Fatalf("unsupported color mode: %s. Expected always, auto, or never", mode)
	}

	if showVersion {
		cfg, err := runner.InitConfigForDisplay(cfgPath, cmdArgs)
		if err == nil {
			printVersionOutput(cfg)
			return
		}
		fmt.Fprint(os.Stdout, defaultSplashText())
		return
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	cfg, err := runner.InitConfig(cfgPath, cmdArgs)
	if err != nil {
		log.Fatal(err)
		return
	}
	printStartupBanner(cfg, true)
	if debugMode && !cfg.Log.Silent {
		fmt.Fprintln(os.Stderr, "[debug] mode")
	}
	r, err := runner.NewEngineWithConfig(cfg, debugMode)
	if err != nil {
		log.Fatal(err)
		return
	}
	go func() {
		<-sigs
		r.Stop()
	}()

	r.Run()
}
