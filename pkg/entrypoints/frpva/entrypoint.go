package frpva

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"runtime/pprof"
	"strings"

	"github.com/wrouesnel/ctxstdio"
	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/version"
	"github.com/wrouesnel/kongutil"

	"github.com/chigopher/pathlib"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/alecthomas/kong"
)

// Name is the name of this subapplication.
const Name = "frpva"

// CLIConfig is the root command line configuration parsed by kong.
type CLIConfig struct {
	Version kong.VersionFlag `help:"Show version number"`

	CpuProfile bool `help:"Enable CPU Profiling"`
	MemProfile bool `help:"Enable Memory Profiling"`

	CpuProfileOutputPath string `default:"${application_name}.cpu.pprof"      help:"CPU Profiling Output Path"`
	MemProfileOutputPath string `default:"${application_name}.mem.pprof"      help:"Memory Profiling Output Path"`
	GoRoutineOutputPath  string `default:"${application_name}.goroutines.txt" help:"Go Routine Dump Output Path"`

	Logging struct {
		Level       string   `default:"info"    help:"logging level"`
		Format      string   `default:"console" enum:"console,json"    help:"logging format (${enum})"`
		OutputPaths []string `default:"stderr"  help:"Paths to log to"`
	} `embed:"" prefix:"log-"`

	ConfigFile *pathlib.Path `default:"${default_configpath}" help:"Path to top-level configuration file"`

	Run RunCmd `cmd:"" default:"1" help:"Run the application (default)"`
}

// nextFreePath returns the first of base.0, base.1, ... which does not exist yet, so repeated
// profile dumps don't overwrite each other.
func nextFreePath(base string) (string, error) {
	for idx := 0; ; idx++ {
		outputPath := fmt.Sprintf("%v.%v", base, idx)
		_, err := os.Stat(outputPath)
		if errors.Is(err, os.ErrNotExist) {
			return outputPath, nil
		}
		if err != nil {
			return "", fmt.Errorf("finding a free profile output path: %w", err)
		}
	}
}

// writeProfile writes the named runtime profile to the next free path after base.
func writeProfile(logger *zap.Logger, name, base string, debug int) {
	if base == "" {
		logger.Warn("Profile requested but writing output disabled", zap.String("profile", name))
		return
	}
	outputPath, err := nextFreePath(base)
	if err != nil {
		logger.Error("Could not write profile", zap.String("profile", name), zap.Error(err))
		return
	}
	// Writing to memory can't fail: a failure can only come from writing the file.
	var buf bytes.Buffer
	_ = pprof.Lookup(name).WriteTo(&buf, debug)
	if err := os.WriteFile(outputPath, buf.Bytes(), 0o600); err != nil {
		logger.Error("Could not write profile", zap.String("profile", name), zap.Error(err))
		return
	}
	logger.Info("Wrote profile", zap.String("profile", name), zap.String("filename", outputPath))
}

// Entrypoint is the real application entrypoint. This structure allows test packages to E2E-style tests invoking commmands
// as though they are on the command line, but using built-in coverage tools. Stub-main under the `cmd` package calls this
// function with os.Args[1:].
func Entrypoint(ctx context.Context, args []string) (exitCode int) {
	stdOut := ctxstdio.StdOut(ctx)
	stdErr := ctxstdio.StdErr(ctx)

	appCtx, appCancel := context.WithCancel(ctx)
	defer appCancel()

	deferredLogs := []string{}

	// Command line parsing can now happen
	vars := kong.Vars{
		"version":            version.Version,
		"default_configpath": fmt.Sprintf("%s.yml", version.Name),
		"application_name":   fmt.Sprintf("%s-%s", version.Name, Name),
	}

	// cli is the root entrypoint config parsed by kong and made available to subcommands via
	// a binding.
	var cli CLIConfig

	// kong asks to exit after --help, --version or a command line error. The request is
	// recorded and returned rather than exiting the process, so tests can run the entrypoint.
	exited := false
	parser := kong.Must(&cli,
		kong.Name(Name),
		kong.Description(version.Description),
		kong.DefaultEnvars(strings.ReplaceAll(version.Name, "-", "_")),
		kong.Writers(stdOut, stdErr),
		kong.Exit(func(code int) {
			if !exited {
				exited, exitCode = true, code
			}
		}),
		kongutil.PathlibMapper(),
		vars)

	kongCtx, err := parser.Parse(args)
	if err != nil && !exited {
		parser.FatalIfErrorf(err)
	}
	if exited {
		return exitCode
	}

	// Initialize logging as soon as possible
	logConfig := zap.NewProductionConfig()
	if err := logConfig.Level.UnmarshalText([]byte(cli.Logging.Level)); err != nil {
		deferredLogs = append(deferredLogs, err.Error())
	}
	logConfig.Encoding = cli.Logging.Format
	logConfig.EncoderConfig.EncodeTime = zapcore.RFC3339TimeEncoder
	if cli.Logging.Format == "console" {
		logConfig.EncoderConfig.EncodeLevel = zapcore.CapitalColorLevelEncoder
	}
	logConfig.OutputPaths = cli.Logging.OutputPaths

	logger, err := logConfig.Build()
	if err != nil {
		// Error unhandled since this is a very early failure
		_, _ = io.WriteString(stdErr, "Failure while building logger\n")
		return 1
	}
	defer func() { _ = logger.Sync() }()

	collectMemoryProfile := func() {
		runtime.GC()
		writeProfile(logger, "allocs", cli.MemProfileOutputPath, 0)
	}
	logGoRoutineProfile := func() {
		writeProfile(logger, "goroutine", cli.GoRoutineOutputPath, 1)
	}
	// Install as the global logger
	defer zap.ReplaceGlobals(logger)()

	logger.Debug("Configuring signal handling")
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, handledSignals...)
	// Stop signal delivery on return so repeated calls (e.g. from tests) don't leak handlers.
	defer func() {
		signal.Stop(sigCh)
		close(sigCh)
	}()
	sigCtx, cancelFn := context.WithCancel(appCtx)
	defer cancelFn()
	go func() {
		for sig := range sigCh {
			switch sig {
			case memProfileSignal:
				logger.Info("Caught signal - collecting memory profile", zap.String("signal", sig.String()))
				collectMemoryProfile()
			case goRoutineDumpSignal:
				logger.Info("Caught signal - dumping current goroutines", zap.String("signal", sig.String()))
				logGoRoutineProfile()
			default:
				logger.Info("Caught signal - exiting", zap.String("signal", sig.String()))
				cancelFn()
			}
		}
		logger.Debug("Signal handling channel closed")
	}()

	// Emit deferred logs
	for _, line := range deferredLogs {
		logger.Error(line)
	}

	// config is the main configuration file.
	config := EntrypointConfig{}
	if err := UnmarshalConfig(cli.ConfigFile, &config); err != nil {
		logger.Error("Could not load configuration file", zap.String("filename", cli.ConfigFile.String()), zap.Error(err))
		return 1
	}

	// Main application context
	kongCtx.BindTo(sigCtx, (*context.Context)(nil))
	// Main command line
	kongCtx.Bind(&cli)
	// Main config file
	kongCtx.Bind(&config)
	// kongCtx if needed.
	kongCtx.Bind(kongCtx)

	if cli.CpuProfile {
		logger.Info("Writing CPU profile", zap.String("filename", cli.CpuProfileOutputPath))
		f, err := os.Create(cli.CpuProfileOutputPath)
		if err != nil {
			logger.Error("Could not create CPU profile output", zap.String("filename", cli.CpuProfileOutputPath), zap.Error(err))
			return 1
		}
		defer f.Close()
		if err := pprof.StartCPUProfile(f); err != nil {
			logger.Error("Could not start CPU profile", zap.Error(err))
			return 1
		}
		defer pprof.StopCPUProfile()
	}

	runErr := kongCtx.Run()
	if runErr != nil {
		logger.Error("Error from command", zap.Error(runErr))
	}

	if cli.MemProfile {
		collectMemoryProfile()
	}

	if runErr != nil {
		logger.Warn("Exiting with error")
		return 1
	}
	logger.Info("Exiting normally")
	return 0
}
