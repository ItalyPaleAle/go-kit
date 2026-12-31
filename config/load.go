package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"github.com/mitchellh/go-homedir"
	yaml "sigs.k8s.io/yaml/goyaml.v3"

	"github.com/italypaleale/go-kit/utils"
)

type LoadConfigOpts struct {
	EnvVar  string
	DirName string
}

func LoadConfig(dst Base, opts LoadConfigOpts) error {
	// Get the path to the config.yaml
	// First, try with the env var
	configFile := os.Getenv(opts.EnvVar)
	if configFile != "" {
		exists, _ := utils.FileExists(configFile)
		if !exists {
			return NewConfigError("Environmental variable "+opts.EnvVar+" points to a file that does not exist", "Error loading config file")
		}
	} else {
		// Look in the default paths
		searchPaths := []string{".", "~/." + opts.DirName, "/etc/" + opts.DirName}

		// Note: It's .yaml not .yml! https://yaml.org/faq.html (insert "it's leviOsa, not levioSA" meme)
		configFile = findConfigFile("config.yaml", searchPaths...)
		if configFile == "" {
			// Ok, if you really, really want to use ".yml"....
			configFile = findConfigFile("config.yml", searchPaths...)
		}

		// Config file not found
		if configFile == "" {
			return NewConfigError("Could not find a configuration file config.yaml in the current folder, '~/."+opts.DirName+"', or '/etc/"+opts.DirName+"'", "Error loading config file")
		}
	}

	// Load the configuration
	// Note that configFile can be empty
	err := loadConfigFile(dst, configFile)
	if err != nil {
		return NewConfigError(err, "Error loading config file")
	}
	dst.SetLoadedConfigPath(configFile)

	return nil
}

// Loads the configuration from a file and from the environment.
// "dst" must be a pointer to a struct.
func loadConfigFile(dst any, filePath string) error {
	data, err := os.ReadFile(filePath) //nolint:gosec
	if err != nil {
		return fmt.Errorf("failed to read config file '%s': %w", filePath, err)
	}

	// Replace values tagged with !file or !envfile with the contents of the files they reference
	doc, err := resolveFileRefs(data, filepath.Dir(filePath))
	if err != nil {
		return fmt.Errorf("failed to resolve file references in config file '%s': %w", filePath, err)
	}

	err = decodeYAML(doc.data, dst)
	if err != nil {
		if len(doc.refLines) > 0 {
			err = doc.redactDecodeError(err, reflect.TypeOf(dst))
		}

		return fmt.Errorf("failed to decode config file '%s': %w", filePath, err)
	}

	return nil
}

func decodeYAML(data []byte, dst any) error {
	yamlDec := yaml.NewDecoder(bytes.NewReader(data))
	yamlDec.KnownFields(true)
	return yamlDec.Decode(dst)
}

func findConfigFile(fileName string, searchPaths ...string) string {
	for _, path := range searchPaths {
		if path == "" {
			continue
		}

		p, _ := homedir.Expand(path)
		if p != "" {
			path = p
		}

		search := filepath.Join(path, fileName)
		exists, _ := utils.FileExists(search)
		if exists {
			return search
		}
	}

	return ""
}
