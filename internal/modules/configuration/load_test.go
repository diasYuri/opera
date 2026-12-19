package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/diasYuri/opera/internal/adapters/platform"
	"github.com/diasYuri/opera/internal/modules/configuration"
)

func fixture(t *testing.T, user, project string) config.Options {
	t.Helper()
	dir := t.TempDir()
	paths := platform.Paths{UserConfig: filepath.Join(dir, "user.toml"), ProjectConfig: filepath.Join(dir, "project.toml")}
	for path, text := range map[string]string{paths.UserConfig: user, paths.ProjectConfig: project} {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return config.Options{Paths: paths}
}

func TestPrecedenceAndProvenance(t *testing.T) {
	opts := fixture(t, "provider='openai'\nmodel='user'\npolicy='trusted'\n[ui]\nno_motion=true", "model='project'\npolicy='read-only'")
	env := map[string]string{"OPERA_MODEL": "environment", "OPERA_UI_NO_MOTION": "false"}
	opts.Env = func(key string) (string, bool) { v, ok := env[key]; return v, ok }
	opts.Flags = map[string]string{"model": "flag"}
	cfg, err := config.Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]config.Value{
		"provider": {Value: "openai", Source: "user"}, "model": {Value: "flag", Source: "flag"},
		"policy": {Value: "read-only", Source: "project"}, "ui.no_motion": {Value: false, Source: "environment"},
		"agents.max_concurrent": {Value: 4, Source: "default"},
		"limits.context_tokens": {Value: 256000, Source: "default"},
	} {
		if got := cfg.Values[key]; got != want {
			t.Errorf("%s: got %#v, want %#v", key, got, want)
		}
	}
	delete(opts.Flags, "model")
	cfg, err = config.Load(opts)
	if err != nil || cfg.String("model") != "environment" {
		t.Fatalf("environment should override project: %v", err)
	}
	delete(env, "OPERA_MODEL")
	cfg, err = config.Load(opts)
	if err != nil || cfg.String("model") != "project" {
		t.Fatalf("project should override user: %v", err)
	}
}

func TestEmptyAndFalseAreExplicit(t *testing.T) {
	opts := fixture(t, "model='user'\n[ui]\naccessible=true", "model=''\n[ui]\naccessible=false")
	cfg, err := config.Load(opts)
	if err != nil || cfg.String("model") != "" || cfg.Bool("ui.accessible") {
		t.Fatalf("empty/false lost: %#v, %v", cfg, err)
	}
}

func TestProjectCannotElevateOrSelectStore(t *testing.T) {
	for _, project := range []string{"policy='trusted'", "[credentials]\nstore='file'", "[search]\nprovider='brave'", "[search.options.brave]\nmax_results=5"} {
		opts := fixture(t, "policy='ask'", project)
		if _, err := config.Load(opts); err == nil {
			t.Errorf("accepted privileged project configuration")
		}
	}
	if _, err := config.Load(fixture(t, "policy='read-only'", "policy='ask'")); err == nil {
		t.Fatal("project elevated read-only")
	}
	opts := fixture(t, "", "")
	opts.Flags = map[string]string{"policy": "trusted"}
	if cfg, err := config.Load(opts); err != nil || cfg.String("policy") != "trusted" {
		t.Fatalf("explicit user flag should be allowed: %v", err)
	}
}

func TestSearchProviderIsExplicitUserSetting(t *testing.T) {
	opts := fixture(t, "[search]\nprovider='brave'", "")
	cfg, err := config.Load(opts)
	if err != nil || cfg.String("search.provider") != "brave" || cfg.Values["search.provider"].Source != "user" {
		t.Fatalf("user search setting = %#v, %v", cfg.Values["search.provider"], err)
	}
	opts = fixture(t, "", "")
	opts.Env = func(key string) (string, bool) {
		if key == "OPERA_SEARCH_PROVIDER" {
			return "brave", true
		}
		return "", false
	}
	cfg, err = config.Load(opts)
	if err != nil || cfg.String("search.provider") != "brave" {
		t.Fatalf("environment search setting = %q, %v", cfg.String("search.provider"), err)
	}
	opts = fixture(t, "[search]\nprovider='disabled'", "")
	cfg, err = config.Load(opts)
	if err != nil || cfg.String("search.provider") != "disabled" {
		t.Fatalf("disabled search setting = %q, %v", cfg.String("search.provider"), err)
	}
	opts = fixture(t, "[search]\nprovider='native'", "")
	cfg, err = config.Load(opts)
	if err != nil || cfg.String("search.provider") != "native" {
		t.Fatalf("native search setting = %q, %v", cfg.String("search.provider"), err)
	}
	opts = fixture(t, "[search]\nprovider='unknown'", "")
	if _, err := config.Load(opts); err == nil {
		t.Fatal("unsupported search provider accepted")
	}
}

func TestWebSearchOptionsAreValidatedAndResolvedPerProvider(t *testing.T) {
	user := "[search]\nprovider='brave'\n[search.options.brave]\nmax_results=8\ncountry='br'\nlanguage='PT'\nallowed_domains='Brave.com, docs.brave.com'\nsafe_search='strict'\n[search.options.openai-subscription]\ncontext_size='low'"
	cfg, err := config.Load(fixture(t, user, ""))
	if err != nil {
		t.Fatal(err)
	}
	brave := cfg.WebSearchDefaults("brave")
	if cfg.String("search.provider") != "brave" || brave.MaxResults != 8 || brave.Country != "BR" || brave.Language != "pt" || brave.SafeSearch != "strict" || strings.Join(brave.AllowedDomains, ",") != "brave.com,docs.brave.com" {
		t.Fatalf("Brave search settings were not resolved: %#v", brave)
	}
	openai := cfg.WebSearchDefaults("openai-subscription")
	if openai.ContextSize != "low" {
		t.Fatalf("OpenAI context size = %q", openai.ContextSize)
	}
	for _, text := range []string{
		"[search.options.brave]\nmax_results=21",
		"[search.options.brave]\ncountry='BRA'",
		"[search.options.brave]\nallowed_domains='https://example.com'",
		"[search.options.brave]\nsafe_search='invalid'",
	} {
		if _, err := config.Load(fixture(t, text, "")); err == nil {
			t.Errorf("accepted invalid search config %q", text)
		}
	}
}

func TestInvalidConfigurationNeverEchoesValues(t *testing.T) {
	const secret = "private-sentinel-do-not-print"
	for _, text := range []string{
		"api_key='" + secret + "'", "model='" + secret,
		"[unknown]\nvalue='" + secret + "'", "[unknown]", "[limits]\ncontext_tokens='" + secret + "'",
		"[ui]\naccessible='true'", "[agents]\nmax_concurrent=0", "[limits]\nprocess_timeout='0s'",
		"[limits]\nshutdown_timeout='25h'", "model=['" + secret + "']", "[ui]\naccessible=1",
	} {
		_, err := config.Load(fixture(t, text, ""))
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("expected safe validation error, got %v", err)
		}
	}
	for _, flags := range []map[string]string{{"provider": "bad\x1b[31m"}, {"model": "bad\x1b[31m"}, {"secret": secret}, {"agents.max_depth": "-1"}, {"ui.no_motion": secret}} {
		opts := fixture(t, "", "")
		opts.Flags = flags
		if _, err := config.Load(opts); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("expected safe flag error, got %v", err)
		}
	}
}

func TestProviderIDIsResolvedByCompositionCatalog(t *testing.T) {
	cfg, err := config.Load(fixture(t, "provider='custom-provider'", ""))
	if err != nil || cfg.String("provider") != "custom-provider" {
		t.Fatalf("custom provider ID should pass generic config validation: cfg=%v err=%v", cfg.String("provider"), err)
	}
}

func TestMissingOptionalFilesAndLimits(t *testing.T) {
	opts := config.Options{Paths: platform.Paths{UserConfig: filepath.Join(t.TempDir(), "missing"), ProjectConfig: filepath.Join(t.TempDir(), "missing")}}
	cfg, err := config.Load(opts)
	if err != nil || cfg.Int("agents.max_concurrent") != 4 || cfg.String("policy") != "trusted" {
		t.Fatalf("defaults: %#v, %v", cfg, err)
	}
	if err := os.WriteFile(opts.Paths.UserConfig, []byte(strings.Repeat(" ", (1<<20)+1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(opts); err == nil {
		t.Fatal("oversized configuration accepted")
	}
}
