package config

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every example in deploy/providers loads: a renamed setting or provider
// breaks the test, not the person who copied the file.
func TestProviderExamplesLoad(t *testing.T) {
	files, err := filepath.Glob("../../deploy/providers/*.env")
	if err != nil || len(files) < 10 {
		t.Fatalf("examples: %v %v", files, err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			env := map[string]string{"TAVILY_API_KEY": "tvly", "TELEGRAM_TOKEN": "tok", "TELEGRAM_CHAT_ID": "-100"}
			fh, err := os.Open(f)
			if err != nil {
				t.Fatal(err)
			}
			defer fh.Close()
			sc := bufio.NewScanner(fh)
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				k, v, ok := strings.Cut(line, "=")
				if !ok {
					t.Fatalf("not KEY=VALUE: %q", line)
				}
				if _, known := env[k]; !known && !slicesContains(configKeys, k) {
					t.Errorf("%s is not a setting the service reads", k)
				}
				env[k] = v
			}
			setEnv(t, env)
			c, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if name := strings.TrimSuffix(filepath.Base(f), ".env"); c.LLMProvider != name {
				t.Errorf("provider %q in %s", c.LLMProvider, f)
			}
		})
	}
}

func slicesContains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
