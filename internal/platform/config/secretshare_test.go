package config_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hexane/atlas/internal/platform/config"
)

func testSecretShareKey() string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i*11 + 5)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func TestSecretShareDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(config.Options{Lookup: env(nil)})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.SecretShare.MaxBytes != 5<<20 {
		t.Errorf("max_bytes default = %d, want 5 MiB", cfg.SecretShare.MaxBytes)
	}
	if cfg.SecretShare.EncryptionKey != "" {
		t.Error("the key has a default")
	}
}

func TestSecretShareFromEnvironment(t *testing.T) {
	t.Parallel()
	key := testSecretShareKey()
	cfg, err := config.Load(config.Options{Lookup: env(map[string]string{
		"ATLAS_SECRETSHARE_ENCRYPTION_KEY": key,
		"ATLAS_SECRETSHARE_MAX_BYTES":      "1048576",
	})})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.SecretShare.EncryptionKey.Reveal() != key {
		t.Error("the key was not loaded from the environment")
	}
	if cfg.SecretShare.MaxBytes != 1<<20 {
		t.Errorf("max_bytes = %d, want 1 MiB", cfg.SecretShare.MaxBytes)
	}
}

func TestSecretShareKeyFromSecretFile(t *testing.T) {
	t.Parallel()
	key := testSecretShareKey()
	path := filepath.Join(t.TempDir(), "secretshare-key")
	if err := os.WriteFile(path, []byte("  "+key+" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Lookup: env(map[string]string{
		"ATLAS_SECRETSHARE_ENCRYPTION_KEY_FILE": path,
	})})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if strings.TrimSpace(cfg.SecretShare.EncryptionKey.Reveal()) != key {
		t.Error("the key was not loaded from the file")
	}
}

func TestInvalidSecretShareKeyIsAConfigErrorWithoutTheKey(t *testing.T) {
	t.Parallel()
	for name, key := range map[string]string{
		"not base64":   "definitely not base64 !!!",
		"16 bytes":     base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")),
		"raw 32 chars": "0123456789abcdef0123456789abcdef",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Load(config.Options{Lookup: env(map[string]string{
				"ATLAS_SECRETSHARE_ENCRYPTION_KEY": key,
			})})
			if err == nil {
				t.Fatal("Load() accepted an invalid key")
			}
			if !strings.Contains(err.Error(), "secretshare.encryption_key") {
				t.Errorf("error does not name the setting: %v", err)
			}
			if strings.Contains(err.Error(), key) {
				t.Errorf("error contains the key: %v", err)
			}
		})
	}
}

func TestSecretShareKeyMustNotBeTheNotificationsKey(t *testing.T) {
	t.Parallel()
	key := testSecretShareKey()
	_, err := config.Load(config.Options{Lookup: env(map[string]string{
		"ATLAS_SECRETSHARE_ENCRYPTION_KEY":   key,
		"ATLAS_NOTIFICATIONS_ENCRYPTION_KEY": key + "\n",
	})})
	if err == nil {
		t.Fatal("Load() accepted one key for both stores")
	}
	if !strings.Contains(err.Error(), "secretshare.encryption_key") || strings.Contains(err.Error(), key) {
		t.Errorf("error = %v", err)
	}

	if _, err := config.Load(config.Options{Lookup: env(map[string]string{
		"ATLAS_SECRETSHARE_ENCRYPTION_KEY":   key,
		"ATLAS_NOTIFICATIONS_ENCRYPTION_KEY": testEncryptionKey(),
	})}); err != nil {
		t.Fatalf("two different keys were refused: %v", err)
	}
}

func TestSecretShareMaxBytesBounds(t *testing.T) {
	t.Parallel()
	for value, ok := range map[string]bool{
		"1023": false, "1024": true, "52428800": true, "52428801": false, "0": false, "-1": false,
	} {
		_, err := config.Load(config.Options{Lookup: env(map[string]string{"ATLAS_SECRETSHARE_MAX_BYTES": value})})
		if ok && err != nil {
			t.Errorf("max_bytes=%s refused: %v", value, err)
		}
		if !ok && (err == nil || !strings.Contains(err.Error(), "secretshare.max_bytes")) {
			t.Errorf("max_bytes=%s: error = %v", value, err)
		}
	}
}

func TestSecretShareKeyCannotBeSetFromYAML(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "atlas.yaml")
	body := "secretshare:\n  encryption_key: " + testSecretShareKey() + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(config.Options{Path: path, Lookup: env(nil)}); err == nil {
		t.Fatal("Load() accepted an encryption key from YAML")
	}

	ok := filepath.Join(t.TempDir(), "atlas.yaml")
	if err := os.WriteFile(ok, []byte("secretshare:\n  max_bytes: 2097152\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Path: ok, Lookup: env(nil)})
	if err != nil || cfg.SecretShare.MaxBytes != 2<<20 {
		t.Fatalf("max_bytes from YAML: cfg=%v err=%v", cfg, err)
	}
}

func TestRenderRedactsTheSecretShareKey(t *testing.T) {
	t.Parallel()
	key := testSecretShareKey()

	cfg := config.Default()
	if got := cfg.Render()["secretshare"].(map[string]any)["encryption_key"]; got != "" {
		t.Errorf("unset key renders as %q, want empty", got)
	}
	cfg.SecretShare.EncryptionKey = config.Secret(key)
	if got := cfg.Render()["secretshare"].(map[string]any)["encryption_key"]; got != "[REDACTED]" {
		t.Errorf("set key renders as %q, want [REDACTED]", got)
	}

	rendered, _ := json.Marshal(cfg.Render())
	direct, _ := json.Marshal(cfg)
	for name, out := range map[string]string{
		"Render": string(rendered), "json.Marshal": string(direct),
		"%+v": fmt.Sprintf("%+v", cfg), "%#v": fmt.Sprintf("%#v", cfg),
	} {
		if strings.Contains(out, key) {
			t.Errorf("%s leaked the encryption key", name)
		}
	}
}

func TestEnvVarsIncludesSecretShare(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"ATLAS_SECRETSHARE_ENCRYPTION_KEY", "ATLAS_SECRETSHARE_MAX_BYTES"} {
		if !slices.Contains(config.EnvVars(), name) {
			t.Errorf("EnvVars() is missing %s", name)
		}
	}
}
