package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/platfarmai/sdk/go/pfclient"
)

// SecretResolver resolves runtime credentials for a ConnectorApp on demand.
// Implementations MUST NOT persist secrets into svc-connect's database.
type SecretResolver interface {
	Resolve(ctx context.Context, app *ConnectorApp) (map[string]string, error)
}

// Known logical secret keys supported across providers.
var standardSecretKeys = []string{
	"app_id",
	"app_secret",
	"corp_id",
	"corp_secret",
	"agent_id",
	"token",
	"encoding_aes_key",
	"encrypt_key",
	"verification_token",
	"public_key",
	"bot_token",
	"webhook_secret",
}

// ConfigSecretResolver loads secrets on-demand from svc-config via pfclient.ConfigNamespace,
// applies optional app.KeyMap remapping, and falls back to PF_CONNECT_<UPPER_APP_KEY>_<UPPER_KEY>.
type ConfigSecretResolver struct {
	pfc *pfclient.Client
}

func NewConfigSecretResolver(pfc *pfclient.Client) *ConfigSecretResolver {
	return &ConfigSecretResolver{pfc: pfc}
}

// validateConfigNamespace enforces that connector secret vault lookups stay strictly
// inside the "connect.*" namespace hierarchy, preventing cross-service vault escape.
func validateConfigNamespace(rawNamespace, appKey string) (string, error) {
	ns := strings.TrimSpace(rawNamespace)
	if ns == "" {
		ak := strings.TrimSpace(appKey)
		if ak == "" {
			return "", fmt.Errorf("appKey is required to derive default configNamespace")
		}
		ns = "connect." + ak
	}
	if !strings.HasPrefix(ns, "connect.") || len(strings.TrimSpace(strings.TrimPrefix(ns, "connect."))) == 0 {
		return "", fmt.Errorf("configNamespace must be empty or start with \"connect.\"")
	}
	if strings.ContainsAny(ns, " \t\r\n/\\") || strings.Contains(ns, "..") {
		return "", fmt.Errorf("configNamespace contains forbidden characters")
	}
	return ns, nil
}

func (r *ConfigSecretResolver) Resolve(ctx context.Context, app *ConnectorApp) (map[string]string, error) {
	if app == nil {
		return nil, fmt.Errorf("connector app is nil")
	}
	app.Hydrate()

	ns, nsErr := validateConfigNamespace(app.ConfigNamespace, app.AppKey)
	if nsErr != nil {
		return nil, nsErr
	}

	rawKV := map[string]string{}
	var configErr error
	if r.pfc != nil && ns != "" {
		kv, _, err := r.pfc.ConfigNamespace(ctx, ns)
		if err != nil {
			configErr = err
		} else {
			for k, v := range kv {
				rawKV[k] = v
			}
		}
	}

	out := make(map[string]string, len(rawKV)+len(standardSecretKeys))
	// Copy all raw keys from svc-config so custom secret_config_key entries (e.g. route HMAC keys) work directly.
	for k, v := range rawKV {
		if strings.TrimSpace(v) != "" {
			out[k] = v
		}
	}

	// Apply explicit key mapping: logicalKey -> configKey in svc-config.
	for logicalKey, cfgKey := range app.KeyMap {
		lk := strings.TrimSpace(logicalKey)
		ck := strings.TrimSpace(cfgKey)
		if lk == "" || ck == "" {
			continue
		}
		if v, ok := lookupCaseInsensitive(rawKV, ck); ok && strings.TrimSpace(v) != "" {
			out[lk] = v
		}
	}

	// Fill standard logical keys via case-insensitive config lookup or env fallback.
	envPrefix := "PF_CONNECT_" + normalizeEnvToken(app.AppKey) + "_"
	for _, lk := range standardSecretKeys {
		if strings.TrimSpace(out[lk]) != "" {
			continue
		}
		if v, ok := lookupCaseInsensitive(rawKV, lk); ok && strings.TrimSpace(v) != "" {
			out[lk] = v
			continue
		}
		// Check mapped key name in env as well, then logical key name in env.
		if mapped := strings.TrimSpace(app.KeyMap[lk]); mapped != "" {
			if ev := strings.TrimSpace(os.Getenv(envPrefix + normalizeEnvToken(mapped))); ev != "" {
				out[lk] = ev
				continue
			}
		}
		if ev := strings.TrimSpace(os.Getenv(envPrefix + normalizeEnvToken(lk))); ev != "" {
			out[lk] = ev
		}
	}

	// Convenience aliases between WeCom corp_id/corp_secret and app_id/app_secret.
	if out["corp_id"] == "" && out["app_id"] != "" {
		out["corp_id"] = out["app_id"]
	}
	if out["app_id"] == "" && out["corp_id"] != "" {
		out["app_id"] = out["corp_id"]
	}
	if out["corp_secret"] == "" && out["app_secret"] != "" {
		out["corp_secret"] = out["app_secret"]
	}
	if out["app_secret"] == "" && out["corp_secret"] != "" {
		out["app_secret"] = out["corp_secret"]
	}

	// If svc-config failed AND we got zero usable values from env fallback, surface the config error.
	if configErr != nil && len(out) == 0 && app.Provider != ProviderSandbox {
		return out, fmt.Errorf("fetch secrets from svc-config namespace %q: %w", ns, configErr)
	}
	return out, nil
}

// ResolveKey fetches an arbitrary key from the resolved secret map or env fallback (used for route HMAC secrets).
func ResolveSecretKey(secrets map[string]string, appKey, key string) string {
	k := strings.TrimSpace(key)
	if k == "" {
		return ""
	}
	if v, ok := lookupCaseInsensitive(secrets, k); ok && strings.TrimSpace(v) != "" {
		return v
	}
	envName := "PF_CONNECT_" + normalizeEnvToken(appKey) + "_" + normalizeEnvToken(k)
	return strings.TrimSpace(os.Getenv(envName))
}

func lookupCaseInsensitive(m map[string]string, key string) (string, bool) {
	if v, ok := m[key]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

func normalizeEnvToken(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
