package frpva

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// envtestKubernetesVersion is the version of the kube-apiserver and etcd the tests run against.
const envtestKubernetesVersion = "1.37.x"

//nolint:gochecknoglobals // the control plane binaries are looked up once for all the tests
var (
	envtestOnce sync.Once
	envtestDir  string
	envtestErr  error
)

// EnvtestAssets returns the directory holding the envtest control plane binaries: KUBEBUILDER_ASSETS
// if it is set, else setup-envtest's download into the build's tools directory. It is exported for
// the integration tests in frpva_test.
func EnvtestAssets() (string, error) {
	if assets := os.Getenv("KUBEBUILDER_ASSETS"); assets != "" {
		return assets, nil
	}
	envtestOnce.Do(func() {
		binDir, err := filepath.Abs(filepath.Join("..", "..", "..", ".bin", "envtest"))
		if err != nil {
			envtestErr = err
			return
		}
		out, err := exec.Command("go", "tool", "setup-envtest", "use", "-p", "path",
			"--bin-dir", binDir, envtestKubernetesVersion).Output()
		if err != nil {
			envtestErr = fmt.Errorf("setup-envtest: %w", err)
			return
		}
		envtestDir = strings.TrimSpace(string(out))
	})
	return envtestDir, envtestErr
}

// DeployDir holds the manifests the tests install.
//
//nolint:gochecknoglobals
var DeployDir = filepath.Join("..", "..", "..", "deploy")
