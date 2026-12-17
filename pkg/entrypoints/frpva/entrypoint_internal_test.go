package frpva

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime/pprof"
	"testing"

	"github.com/chigopher/pathlib"
	"github.com/open-policy-agent/cert-controller/pkg/rotator"
	"github.com/spf13/afero"
	"github.com/wrouesnel/ctxstdio"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	. "gopkg.in/check.v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func Test(t *testing.T) { TestingT(t) }

var errInjected = errors.New("injected failure")

// EntrypointSuite runs the entrypoint as the command line does, logging to a file.
type EntrypointSuite struct {
	dir     string
	logPath string
}

var _ = Suite(&EntrypointSuite{})

func (s *EntrypointSuite) SetUpTest(c *C) {
	s.dir = c.MkDir()
	s.logPath = filepath.Join(s.dir, "log.json")
}

// run invokes the entrypoint with an empty config file, logging as JSON to s.logPath, and
// returns its exit code and standard error.
func (s *EntrypointSuite) run(c *C, args ...string) (int, string) {
	configPath := filepath.Join(s.dir, "config.yml")
	c.Assert(os.WriteFile(configPath, []byte("{}\n"), 0o600), IsNil)
	stdErr := new(bytes.Buffer)
	ctx := ctxstdio.Set(context.Background(), io.Discard, stdErr, os.Stdin)
	base := []string{"--config-file", configPath, "--log-format", "json", "--log-output-paths", s.logPath}
	return Entrypoint(ctx, append(base, args...)), stdErr.String()
}

func (s *EntrypointSuite) log(c *C) string {
	data, err := os.ReadFile(s.logPath)
	c.Assert(err, IsNil)
	return string(data)
}

// The run command fails at once without a namespace, which lets these tests see what happens
// around a command without a cluster.
const noNamespace = ".*the operator namespace must be set.*"

func (s *EntrypointSuite) TestInvalidLogLevelIsReportedAndTheDefaultUsed(c *C) {
	code, _ := s.run(c, "--log-level", "loud", "run", "--namespace", "")
	c.Check(code, Equals, 1)
	c.Check(s.log(c), Matches, `(?s).*unrecognized level: \\"loud\\".*`+noNamespace)
}

func (s *EntrypointSuite) TestUnwritableLogFails(c *C) {
	code, stdErr := s.run(c, "--log-output-paths", filepath.Join(s.dir, "missing", "log"))
	c.Check(code, Equals, 1)
	c.Check(stdErr, Equals, "Failure while building logger\n")
}

func (s *EntrypointSuite) TestHelpExits(c *C) {
	code, _ := s.run(c, "--help")
	c.Check(code, Equals, 0)
}

func (s *EntrypointSuite) TestCPUProfileIsWritten(c *C) {
	profile := filepath.Join(s.dir, "cpu.pprof")
	code, _ := s.run(c, "--cpu-profile", "--cpu-profile-output-path", profile, "run", "--namespace", "")
	c.Check(code, Equals, 1)
	info, err := os.Stat(profile)
	c.Assert(err, IsNil)
	c.Check(info.Size() > 0, Equals, true)
}

func (s *EntrypointSuite) TestCPUProfileFailuresStopTheCommand(c *C) {
	code, _ := s.run(c, "--cpu-profile", "--cpu-profile-output-path", filepath.Join(s.dir, "missing", "cpu.pprof"))
	c.Check(code, Equals, 1)
	c.Check(s.log(c), Matches, "(?s).*Could not create CPU profile output.*")

	// Only one CPU profile can be taken at a time.
	c.Assert(pprof.StartCPUProfile(io.Discard), IsNil)
	defer pprof.StopCPUProfile()
	code, _ = s.run(c, "--cpu-profile", "--cpu-profile-output-path", filepath.Join(s.dir, "cpu.pprof"))
	c.Check(code, Equals, 1)
	c.Check(s.log(c), Matches, "(?s).*Could not start CPU profile.*")
}

func (s *EntrypointSuite) TestMemoryProfileIsWrittenAtExit(c *C) {
	code, _ := s.run(c, "--mem-profile", "--mem-profile-output-path", filepath.Join(s.dir, "mem.pprof"), "run", "--namespace", "")
	c.Check(code, Equals, 1)
	_, err := os.Stat(filepath.Join(s.dir, "mem.pprof.0"))
	c.Check(err, IsNil)
}

func (s *EntrypointSuite) TestInvalidConfigFileFails(c *C) {
	configPath := filepath.Join(s.dir, "invalid.yml")
	c.Assert(os.WriteFile(configPath, []byte("key: [\n"), 0o600), IsNil)
	code, _ := s.run(c, "--config-file", configPath)
	c.Check(code, Equals, 1)
	c.Check(s.log(c), Matches, "(?s).*Could not load configuration file.*parsing configuration.*")
}

type ConfigSuite struct{}

var _ = Suite(&ConfigSuite{})

func (s *ConfigSuite) TestShippedConfigLoads(c *C) {
	fs := afero.NewMemMapFs()
	shipped, err := os.ReadFile(filepath.Join("..", "..", "..", "finite-resource-proportional-vertical-autoscaler.yml"))
	c.Assert(err, IsNil)
	path := pathlib.NewPath("/config.yml", pathlib.PathWithAfero(fs))
	c.Assert(path.WriteFile(shipped), IsNil)
	c.Check(UnmarshalConfig(path, &EntrypointConfig{}), IsNil)
}

func (s *ConfigSuite) TestMissingConfigFails(c *C) {
	path := pathlib.NewPath("/missing.yml", pathlib.PathWithAfero(afero.NewMemMapFs()))
	c.Check(UnmarshalConfig(path, &EntrypointConfig{}), ErrorMatches, "reading configuration: .*")
}

// ProfileSuite writes profiles, logging to an observer.
type ProfileSuite struct {
	logger *zap.Logger
	logs   *observer.ObservedLogs
	dir    string
}

var _ = Suite(&ProfileSuite{})

func (s *ProfileSuite) SetUpTest(c *C) {
	core, logs := observer.New(zapcore.DebugLevel)
	s.logger, s.logs, s.dir = zap.New(core), logs, c.MkDir()
}

func (s *ProfileSuite) messages() []string {
	out := []string{}
	for _, entry := range s.logs.TakeAll() {
		out = append(out, entry.Message)
	}
	return out
}

func (s *ProfileSuite) TestProfilesDoNotOverwriteEachOther(c *C) {
	base := filepath.Join(s.dir, "goroutines.txt")
	writeProfile(s.logger, "goroutine", base, 1)
	writeProfile(s.logger, "goroutine", base, 1)
	for _, name := range []string{"goroutines.txt.0", "goroutines.txt.1"} {
		data, err := os.ReadFile(filepath.Join(s.dir, name))
		c.Assert(err, IsNil)
		c.Check(string(data), Matches, "(?s)goroutine profile: total.*")
	}
	c.Check(s.messages(), DeepEquals, []string{"Wrote profile", "Wrote profile"})
}

func (s *ProfileSuite) TestProfileWithoutAPathIsNotWritten(c *C) {
	writeProfile(s.logger, "allocs", "", 0)
	c.Check(s.messages(), DeepEquals, []string{"Profile requested but writing output disabled"})
}

func (s *ProfileSuite) TestUnusablePathsAreReported(c *C) {
	// A path below a regular file can't be looked at.
	file := filepath.Join(s.dir, "file")
	c.Assert(os.WriteFile(file, nil, 0o600), IsNil)
	writeProfile(s.logger, "allocs", filepath.Join(file, "mem.pprof"), 0)

	// A free path whose file can't be created: a link to a missing directory.
	link := filepath.Join(s.dir, "mem.pprof")
	c.Assert(os.Symlink(filepath.Join(s.dir, "missing", "mem.pprof"), link+".0"), IsNil)
	writeProfile(s.logger, "allocs", link, 0)

	entries := s.logs.TakeAll()
	c.Assert(entries, HasLen, 2)
	c.Check(entries[0].ContextMap()["error"], Matches, "finding a free profile output path: .*not a directory")
	c.Check(entries[1].ContextMap()["error"], Matches, ".*no such file or directory")
}

// RunSuite exercises the operator's setup against an envtest API server.
type RunSuite struct {
	env           *envtest.Environment
	cfg           *rest.Config
	kubeconfig    string
	hadKubeconfig bool
}

var _ = Suite(&RunSuite{})

func (s *RunSuite) SetUpSuite(c *C) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" && testing.Short() {
		c.Skip("needs the envtest control plane, which -short doesn't download")
	}
	assets, err := EnvtestAssets()
	c.Assert(err, IsNil)
	s.env = &envtest.Environment{
		BinaryAssetsDirectory: assets,
		CRDDirectoryPaths:     []string{filepath.Join(DeployDir, "crd")},
		ErrorIfCRDPathMissing: true,
	}
	s.cfg, err = s.env.Start()
	c.Assert(err, IsNil)
}

func (s *RunSuite) TearDownSuite(c *C) {
	if s.env != nil {
		c.Check(s.env.Stop(), IsNil)
	}
}

func (s *RunSuite) SetUpTest(c *C) {
	s.kubeconfig, s.hadKubeconfig = os.LookupEnv("KUBECONFIG")
}

func (s *RunSuite) TearDownTest(c *C) {
	if s.hadKubeconfig {
		c.Assert(os.Setenv("KUBECONFIG", s.kubeconfig), IsNil)
	} else {
		c.Assert(os.Unsetenv("KUBECONFIG"), IsNil)
	}
}

func runCmd() *RunCmd {
	return &RunCmd{
		Namespace:              "frpva-system",
		PolicyName:             "default",
		MetricsBindAddress:     "0",
		HealthProbeBindAddress: "0",
		WebhookCertMode:        CertModeExternal,
	}
}

func (s *RunSuite) TestKubeconfigIsLoaded(c *C) {
	r := runCmd()
	r.Kubeconfig = filepath.Join(c.MkDir(), "missing")
	c.Check(r.Run(context.Background(), &EntrypointConfig{}), ErrorMatches, "loading kubeconfig: .*")
}

const kubeconfig = `apiVersion: v1
kind: Config
clusters: [{name: test, cluster: {server: "https://127.0.0.1:1"}}]
users: [{name: test, user: {token: test}}]
contexts: [{name: test, context: {cluster: test, user: test}}]
current-context: test
`

func (s *RunSuite) TestDefaultClientConfiguration(c *C) {
	// Without --kubeconfig, the operator uses the in-cluster configuration, and failing that the
	// kubeconfig files of the KUBECONFIG environment variable.
	dir := c.MkDir()
	c.Assert(os.Setenv("KUBECONFIG", filepath.Join(dir, "missing")), IsNil)
	_, err := runCmd().restConfig()
	c.Check(err, ErrorMatches, "loading kubernetes client configuration: .*")

	path := filepath.Join(dir, "config")
	c.Assert(os.WriteFile(path, []byte(kubeconfig), 0o600), IsNil)
	c.Assert(os.Setenv("KUBECONFIG", path), IsNil)
	cfg, err := runCmd().restConfig()
	c.Assert(err, IsNil)
	c.Check(cfg.Host, Equals, "https://127.0.0.1:1")
}

func (s *RunSuite) TestManagerCreationErrors(c *C) {
	r := runCmd()
	r.HealthProbeBindAddress = "not an address"
	c.Check(r.run(context.Background(), s.cfg), ErrorMatches, "creating manager: .*")
}

func (s *RunSuite) TestManagerStartErrors(c *C) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	c.Assert(err, IsNil)
	defer busy.Close()
	r := runCmd()
	r.MetricsBindAddress = busy.Addr().String()
	c.Check(r.run(context.Background(), s.cfg), ErrorMatches, "running manager: .*")
}

func (s *RunSuite) TestSelfManagedCertificatesNeedANamespace(c *C) {
	r := runCmd()
	r.Namespace = ""
	r.WebhookCertMode = CertModeSelfManaged
	c.Check(r.run(context.Background(), s.cfg), ErrorMatches, "setting up webhook certificate rotation: .*")
}

// refusingManager is a real manager which refuses to register some things, as a manager does
// once it is running.
type refusingManager struct {
	manager.Manager
	refuseAdd     func(manager.Runnable) bool
	refuseHealthz bool
	refuseReadyz  bool
}

func (m *refusingManager) Add(r manager.Runnable) error {
	if m.refuseAdd != nil && m.refuseAdd(r) {
		return errInjected
	}
	return m.Manager.Add(r) //nolint:wrapcheck
}

func (m *refusingManager) AddHealthzCheck(name string, check healthz.Checker) error {
	if m.refuseHealthz {
		return errInjected
	}
	return m.Manager.AddHealthzCheck(name, check) //nolint:wrapcheck
}

func (m *refusingManager) AddReadyzCheck(name string, check healthz.Checker) error {
	if m.refuseReadyz {
		return errInjected
	}
	return m.Manager.AddReadyzCheck(name, check) //nolint:wrapcheck
}

func (s *RunSuite) TestRegistrationErrors(c *C) {
	isController := func(r manager.Runnable) bool { _, ok := r.(reconcile.Reconciler); return ok }
	isRotator := func(r manager.Runnable) bool { _, ok := r.(*rotator.CertRotator); return ok }
	isWebhook := func(r manager.Runnable) bool { _, ok := r.(*deferredRunnable); return ok }
	for _, tc := range []struct {
		refuse  refusingManager
		managed bool
		want    string
	}{
		{refusingManager{refuseAdd: isController}, false, "building rebalancer: .*"},
		{refusingManager{refuseAdd: isWebhook}, false, "adding webhook server: .*"},
		{refusingManager{refuseHealthz: true}, false, "adding health check: .*"},
		{refusingManager{refuseReadyz: true}, false, "adding readiness check: .*"},
		{refusingManager{refuseAdd: isRotator}, true, "setting up webhook certificate rotation: .*"},
	} {
		r := runCmd()
		if tc.managed {
			r.WebhookCertMode = CertModeSelfManaged
		}
		r.newManager = func(cfg *rest.Config, opts manager.Options) (manager.Manager, error) {
			mgr, err := manager.New(cfg, opts)
			refusing := tc.refuse
			refusing.Manager = mgr
			return &refusing, err
		}
		c.Check(r.run(context.Background(), s.cfg), ErrorMatches, tc.want)
	}
}

// syncingCache is a cache which reports whether it synced.
type syncingCache struct {
	cache.Cache
	synced bool
}

func (s *syncingCache) WaitForCacheSync(context.Context) bool { return s.synced }

// startedRunnable records that it started.
type startedRunnable struct{ started bool }

func (r *startedRunnable) Start(context.Context) error {
	r.started = true
	return nil
}

type DeferredRunnableSuite struct{}

var _ = Suite(&DeferredRunnableSuite{})

func (s *DeferredRunnableSuite) TestStartsOnceReadyAndSynced(c *C) {
	ready := make(chan struct{})
	close(ready)
	inner := &startedRunnable{}
	d := &deferredRunnable{ready: ready, cache: &syncingCache{synced: true}, runnable: inner}
	c.Check(d.Start(context.Background()), IsNil)
	c.Check(inner.started, Equals, true)
	c.Check(d.NeedLeaderElection(), Equals, false, Commentf("every replica serves the webhook"))
}

func (s *DeferredRunnableSuite) TestNotStartedIfStoppedFirst(c *C) {
	inner := &startedRunnable{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d := &deferredRunnable{ready: make(chan struct{}), cache: &syncingCache{synced: true}, runnable: inner}
	c.Check(d.Start(ctx), IsNil)
	c.Check(inner.started, Equals, false)

	ready := make(chan struct{})
	close(ready)
	d = &deferredRunnable{ready: ready, cache: &syncingCache{synced: false}, runnable: inner}
	c.Check(d.Start(context.Background()), IsNil)
	c.Check(inner.started, Equals, false, Commentf("a cache which never synced was stopped"))
}
