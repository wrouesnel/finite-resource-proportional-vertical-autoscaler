package frpva

import (
	"fmt"

	"github.com/chigopher/pathlib"
	"go.yaml.in/yaml/v4"
)

// UnmarshalConfig wraps the yaml.Unmarshaling process for entrypoint configuration files.
// This includes ensuring that the necessary providers from other parts of the application
// are loaded.
func UnmarshalConfig(path *pathlib.Path, config *EntrypointConfig) error {
	data, err := path.ReadFile()
	if err != nil {
		return fmt.Errorf("reading configuration: %w", err)
	}
	if err := yaml.Load(data, config, YamlOption()); err != nil {
		return fmt.Errorf("parsing configuration: %w", err)
	}
	return nil
}

// YamlOption returns the correct YAML options for decoding entrypoint configuration.
func YamlOption() yaml.Option {
	return yaml.Options()
}

// EntrypointConfig unmarshals to configure the application.
type EntrypointConfig struct {
}
