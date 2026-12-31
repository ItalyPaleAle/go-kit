package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yaml "sigs.k8s.io/yaml/goyaml.v3"
)

// redactTestLevel is decoded with a method that returns an error containing the value
type redactTestLevel string

func (l *redactTestLevel) UnmarshalYAML(node *yaml.Node) error {
	if node.Value != "info" {
		return fmt.Errorf("invalid level %q", node.Value)
	}
	*l = redactTestLevel(node.Value)
	return nil
}

// redactTestWrapped is decoded with a method that wraps the errors from the decoder
type redactTestWrapped struct {
	Port int
}

func (w *redactTestWrapped) UnmarshalYAML(node *yaml.Node) error {
	var dst struct {
		Port int `yaml:"port"`
	}
	err := node.Decode(&dst)
	if err != nil {
		return fmt.Errorf("invalid section: %w", err)
	}
	w.Port = dst.Port
	return nil
}

// redactTestPanic is decoded with a method that panics unless the value is the one in the test
type redactTestPanic string

func (p *redactTestPanic) UnmarshalYAML(node *yaml.Node) error {
	if node.Value != "hunter2pwd" {
		panic("unexpected value")
	}
	return errors.New("bad value " + node.Value)
}

type redactTestConfig struct {
	Token   string             `yaml:"token"`
	Port    int                `yaml:"port"`
	Timeout time.Duration      `yaml:"timeout"`
	Addr    netip.Addr         `yaml:"addr"`
	Level   redactTestLevel    `yaml:"level"`
	Section *redactTestWrapped `yaml:"section"`
	Panic   redactTestPanic    `yaml:"panic"`
	Map     map[string]int     `yaml:"map"`
}

func TestLoadConfigFile_RedactsReferencedValues(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{ //nolint:gosec // These are fake secrets used as test fixtures
		"short.txt":     "hunter2pwd",
		"long.txt":      "hunter2 correct horse battery staple",
		"backticks.txt": "hunter2` into `x",
		"multiline.txt": "hunter2\ncorrect horse",
		"addr.txt":      "192.0.2.1",
		"secrets.env":   "TOKEN=hunter2pwd\n",
	}
	for name, content := range files {
		err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
		require.NoError(t, err)
	}

	tests := []struct {
		name string
		yaml string
		// The error must end with this string
		wantErr string
	}{
		{
			name:    "short value of the wrong type",
			yaml:    "\nport: !file short.txt\n",
			wantErr: "yaml: unmarshal errors:\n  line 2: cannot unmarshal !!str into int",
		},
		{
			name:    "long value of the wrong type",
			yaml:    "timeout: !file long.txt\n",
			wantErr: "yaml: unmarshal errors:\n  line 1: cannot unmarshal !!str into time.Duration",
		},
		{
			name:    "value with backticks",
			yaml:    "port: !file backticks.txt\n",
			wantErr: "yaml: unmarshal errors:\n  line 1: cannot unmarshal !!str into int",
		},
		{
			name:    "value with multiple lines",
			yaml:    "port: !file multiline.txt\n",
			wantErr: "yaml: unmarshal errors:\n  line 1: cannot unmarshal !!str into int",
		},
		{
			name:    "value from an env file",
			yaml:    "port: !envfile secrets.env TOKEN\n",
			wantErr: "yaml: unmarshal errors:\n  line 1: cannot unmarshal !!str into int",
		},
		{
			name:    "value used through an alias",
			yaml:    "token: &secret !file short.txt\n\nport: *secret\n",
			wantErr: "yaml: unmarshal errors:\n  line 1: cannot unmarshal !!str into int",
		},
		{
			name:    "value as an unknown field",
			yaml:    "!file short.txt : foo\n",
			wantErr: "yaml: unmarshal errors:\n  line 1: invalid value: " + omittedDetails,
		},
		{
			name:    "value as an unknown field through an alias",
			yaml:    "token: &secret !file short.txt\n*secret : foo\n",
			wantErr: "yaml: unmarshal errors:\n  line 2: invalid value: " + omittedDetails,
		},
		{
			name:    "value as a duplicate key",
			yaml:    "map:\n  hunter2pwd: 1\n  !file short.txt : 2\n",
			wantErr: "yaml: unmarshal errors:\n  line 3: invalid value: " + omittedDetails,
		},
		{
			name:    "value rejected by UnmarshalText",
			yaml:    "token: !file long.txt\naddr: !file short.txt\n",
			wantErr: "invalid value, possibly from a file referenced on line 1, 2: " + omittedDetails,
		},
		{
			name:    "value rejected by UnmarshalYAML",
			yaml:    "level: !file short.txt\n",
			wantErr: "invalid value, possibly from a file referenced on line 1: " + omittedDetails,
		},
		{
			name:    "error from the decoder wrapped by UnmarshalYAML",
			yaml:    "section:\n  port: !file short.txt\n",
			wantErr: "yaml: unmarshal errors:\n  line 2: cannot unmarshal !!str into int",
		},
		{
			name:    "UnmarshalYAML panics with a different value",
			yaml:    "panic: !file short.txt\n",
			wantErr: "invalid value, possibly from a file referenced on line 1: " + omittedDetails,
		},
		{
			name:    "values in the document are not redacted",
			yaml:    "token: !file short.txt\nport: abc\nnope: 1\n",
			wantErr: "yaml: unmarshal errors:\n  line 2: cannot unmarshal !!str `abc` into int\n  line 3: field nope not found in type config.redactTestConfig",
		},
		{
			name:    "values in the document are not redacted together with referenced values",
			yaml:    "port: abc\ntimeout: !file short.txt\n",
			wantErr: "yaml: unmarshal errors:\n  line 1: cannot unmarshal !!str `abc` into int\n  line 2: cannot unmarshal !!str into time.Duration",
		},
		{
			name:    "values in the document are not redacted when a placeholder can't be decoded",
			yaml:    "addr: !file addr.txt\nport: abc\n",
			wantErr: "yaml: unmarshal errors:\n  line 2: cannot unmarshal !!str `abc` into int",
		},
		{
			name:    "custom errors about values in the document are not redacted",
			yaml:    "token: !file short.txt\nlevel: verbose\n",
			wantErr: `: invalid level "verbose"`,
		},
		{
			name:    "wrapped errors about values in the document are not redacted",
			yaml:    "token: !file short.txt\nsection:\n  port: abc\n",
			wantErr: ": invalid section: yaml: unmarshal errors:\n  line 3: cannot unmarshal !!str `abc` into int",
		},
		{
			name:    "documents without references are not redacted",
			yaml:    "port: hunter\n",
			wantErr: "yaml: unmarshal errors:\n  line 1: cannot unmarshal !!str `hunter` into int",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			configPath := filepath.Join(dir, "config.yaml")
			err := os.WriteFile(configPath, []byte(tc.yaml), 0o600)
			require.NoError(t, err)

			err = loadConfigFile(&redactTestConfig{}, configPath)
			require.Error(t, err)
			assert.Regexp(t, "^failed to decode config file '[^']+': ", err.Error())
			assert.True(t, strings.HasSuffix(err.Error(), tc.wantErr), "unexpected error: %s", err)
			assert.NotContains(t, err.Error(), "hunter2")
			assert.NotContains(t, err.Error(), "correct")
		})
	}
}
