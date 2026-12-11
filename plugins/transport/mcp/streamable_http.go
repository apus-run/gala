package mcp

import (
	"errors"
	"fmt"
	"reflect"
)

type streamableHTTPConfig struct {
	path         string
	metadataPath string
	certFile     string
	keyFile      string
}

// mcp-go's functional options store these listener settings privately, and its
// Start method cannot serve on a pre-bound listener. Read the settings from
// the pinned transport so existing HTTPOptions work with Gala's listener.
// A layout change must fail startup instead of silently disabling TLS or routing.
func readStreamableHTTPConfig(transport any) (streamableHTTPConfig, error) {
	var cfg streamableHTTPConfig
	value := reflect.Indirect(reflect.ValueOf(transport))
	if value.Kind() != reflect.Struct {
		return cfg, errors.New("mcp: unsupported streamable HTTP transport")
	}
	for _, field := range []struct {
		name string
		dest *string
	}{
		{"endpointPath", &cfg.path},
		{"protectedResourceMetadataPath", &cfg.metadataPath},
		{"tlsCertFile", &cfg.certFile},
		{"tlsKeyFile", &cfg.keyFile},
	} {
		setting := value.FieldByName(field.name)
		if setting.Kind() != reflect.String {
			return streamableHTTPConfig{}, fmt.Errorf("mcp: unsupported streamable HTTP configuration field %q", field.name)
		}
		*field.dest = setting.String()
	}
	if (cfg.certFile == "") != (cfg.keyFile == "") {
		return streamableHTTPConfig{}, errors.New("mcp: both TLS certificate and key files are required")
	}
	return cfg, nil
}

func (c streamableHTTPConfig) matches(path string) bool {
	return path == c.path || c.metadataPath != "" && path == c.metadataPath
}
