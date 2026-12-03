package config

import (
	"fmt"
)

func (c *fileConfig) configForHost(hostname string) (*HostConfig, error) {
	hosts, err := c.hostEntries()
	if err != nil {
		return nil, fmt.Errorf("failed to parse hosts config: %w", err)
	}

	for _, hc := range hosts {
		if hc.Host == hostname {
			return hc, nil
		}
	}
	return nil, &NotFoundError{fmt.Errorf("could not find config entry for %q", hostname)}
}

// HasExplicitValue reports whether the environment or a configuration file
// gives key a value for hostname. A default that Get falls back to does not
// count, and GetWithSource can't tell it apart: it names ConfigFile() as the
// source of a default too.
func HasExplicitValue(cfg Config, hostname, key string) bool {
	fc, ok := cfg.(*fileConfig)
	if !ok {
		return false
	}
	if _, source, _ := fc.GetWithSource(hostname, key, true); source != ConfigFile() {
		return true
	}
	key = ConfigKeyEquivalence(key)
	if hostCfg, err := fc.configForHost(hostname); err == nil {
		if value, _ := hostCfg.GetStringValue(key); value != "" {
			return true
		}
	}
	value, _ := fc.GetStringValue(key)
	return value != ""
}

// HostUsesKeyring reports whether the host's own config entry sets use_keyring
// to "true". GetWithSource reads the keyring under the same rule, so the
// environment and the top-level config do not count.
func HostUsesKeyring(cfg Config, hostname string) bool {
	fc, ok := cfg.(*fileConfig)
	if !ok {
		return false
	}
	hostCfg, err := fc.configForHost(hostname)
	if err != nil {
		return false
	}
	useKeyring, _ := hostCfg.GetStringValue("use_keyring")
	return useKeyring == "true"
}
