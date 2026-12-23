package config

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Expected values come from python-dotenv, which read these files before.
func TestParseDotenvLikePython(t *testing.T) {
	text := strings.Join([]string{
		"\uFEFF# a comment",
		"PLAIN=value",
		"  export EXPORTED = spaced out  ",
		"DOLLAR=Pa$Word99",
		`DOLLAR2="x$5y"`,
		"HASH=smtp$KEY#1",
		"COMMENT=value # comment",
		"EMPTY=",
		"EMPTY2= # comment",
		`SINGLE='it\'s ${PLAIN} \n'`,
		`DOUBLE="tab\tquote\" end" # comment`,
		"MULTI=\"one\ntwo\"",
		"REF=${PLAIN}-${OUTER}-${NONE:-default}-${NONE}",
		"JUST_A_NAME",
		"= no name",
		`BROKEN="unterminated`,
		"WINDOWS=yes\r",
		"PLAIN2=a=b",
	}, "\n")
	got, skipped := parseDotenv(text, func(k string) (string, bool) { return "outer", k == "OUTER" })
	want := map[string]string{
		"PLAIN": "value", "EXPORTED": "spaced out", "DOLLAR": "Pa$Word99", "DOLLAR2": "x$5y", "HASH": "smtp$KEY#1",
		"COMMENT": "value", "EMPTY": "", "EMPTY2": "", "SINGLE": `it's value \n`, "DOUBLE": "tab\tquote\" end",
		"MULTI": "one\ntwo", "REF": "value-outer-default-", "WINDOWS": "yes", "PLAIN2": "a=b",
	}
	if !maps.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if !slices.Equal(skipped, []int{16, 17}) { // MULTI takes two lines
		t.Errorf("skipped lines %v", skipped)
	}
}

func from(vars map[string]string) (*Config, error) {
	return FromLookup(func(k string) (string, bool) { v, ok := vars[k]; return v, ok })
}

func TestSettings(t *testing.T) {
	c, err := from(nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Production || c.MailEnabled() || !c.TranscodeVideo || !c.RateLimitEnabled || !c.SMTPStartTLS || c.Port != 8000 ||
		!filepath.IsAbs(c.DatabasePath) || !filepath.IsAbs(c.UploadDir) {
		t.Errorf("defaults: %+v", c)
	}

	c, err = from(map[string]string{
		"ENV": "production", "SITE_URL": "https://example.com/", "SECRET_KEY": "change-me-in-production",
		"KEEP_RAW_UPLOADS": " Yes ", "TRANSCODE_VIDEOS": "false", "RUN_EMAIL_WORKER": "",
		"TRANSCODE_CONCURRENCY": "0", "EMAIL_LEASE_SECONDS": "1", "PORT": " 9000 ",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !c.Production || c.SiteURL != "https://example.com" || c.SecretKey != "" || !c.KeepRawUploads || c.TranscodeVideo ||
		c.RunEmailWorker || c.TranscodeConcurrency != 1 || c.EmailLease != 30*time.Second || c.Port != 9000 {
		t.Errorf("settings: %+v", c)
	}
	if _, err := from(map[string]string{"PORT": "http"}); err == nil || !strings.Contains(err.Error(), "PORT") {
		t.Errorf("a port that is no number: %v", err)
	}
}

func TestLoadPrefersTheEnvironment(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile(".env", []byte("HOST=from-file\nSITE_URL=https://file.example\nnonsense line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST", "from-environment")
	c, err := Load()
	if err != nil || c.Host != "from-environment" || c.SiteURL != "https://file.example" {
		t.Errorf("Load = %+v, %v", c, err)
	}
}
