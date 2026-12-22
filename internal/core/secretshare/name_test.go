package secretshare_test

import (
	"strings"
	"testing"

	"github.com/hexane/atlas/internal/core/secretshare"
)

func TestSanitizeName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		".env":                               ".env",
		"report.pdf":                         "report.pdf",
		"../../etc/passwd":                   "passwd",
		`C:\Users\me\id_rsa`:                 "id_rsa",
		"a:b*c?.txt":                         "a_b_c_.txt",
		"invoice\u202Efdp.exe":               "invoicefdp.exe",
		"line\nbreak.txt":                    "linebreak.txt",
		"trailing. . ":                       "trailing",
		"CON.txt":                            "_CON.txt",
		"nul":                                "_nul",
		"":                                   "secret.bin",
		"..":                                 "secret.bin",
		"   ":                                "secret.bin",
		"\u202E":                             "secret.bin",
		"résumé.txt":                         "résumé.txt",
		strings.Repeat("a", 200) + ".tar.gz": strings.Repeat("a", 128-3) + ".gz",
	} {
		if got := secretshare.SanitizeName(in, secretshare.DefaultFileName); got != want {
			t.Errorf("SanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("é", 100)
	if got := secretshare.SanitizeName(long, "x"); len(got) > secretshare.MaxNameBytes || !strings.HasPrefix(long, got) {
		t.Errorf("multi-byte truncation broke a character: %q", got)
	}
}

func TestIsRiskyName(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		"setup.exe": true, "RUN.SH": true, "page.html": true, "macro.docm": true, "x.exe.": true,
		".env": false, "id_rsa": false, "notes.txt": false, "exe": false,
	} {
		if got := secretshare.IsRiskyName(name); got != want {
			t.Errorf("IsRiskyName(%q) = %v, want %v", name, got, want)
		}
	}
}
