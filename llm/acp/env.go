// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package acp

import (
	"sort"
	"strings"
)

// BaseEnv is what every agent inherits: enough to find programs, locate
// its home, render text and reach the network (CA bundles, proxies), and
// nothing that is usually a secret. Config.PassEnv adds to it.
var BaseEnv = []string{
	"PATH", "HOME", "USER", "LOGNAME", "TMPDIR",
	"LANG", "LANGUAGE", "LC_*", "TZ",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NIX_SSL_CERT_FILE",
	"NODE_EXTRA_CA_CERTS",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "no_proxy",
}

// agentEnv builds the agent's environment from parent (os.Environ()):
// the variables BaseEnv and cfg.PassEnv name, then cfg.Env on top.
func agentEnv(parent []string, cfg Config) []string {
	patterns := append(append([]string(nil), BaseEnv...), cfg.PassEnv...)
	vars := map[string]string{}
	for _, kv := range parent {
		k, v, ok := strings.Cut(kv, "=")
		if ok && k != "" && matchEnv(patterns, k) {
			vars[k] = v
		}
	}
	for _, kv := range cfg.Env {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			vars[k] = v
		}
	}
	out := make([]string, 0, len(vars))
	for k, v := range vars {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

func matchEnv(patterns []string, name string) bool {
	for _, p := range patterns {
		if prefix, ok := strings.CutSuffix(p, "*"); ok {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		} else if p == name {
			return true
		}
	}
	return false
}

// envNames lists the variable names of env, for logs (never values).
func envNames(env []string) []string {
	names := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		names = append(names, k)
	}
	return names
}
