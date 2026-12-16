package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSyncRefusesImplicitFullCrawl(t *testing.T) {
	cmd := exec.Command("go", "run", ".", "sync", "--once", "--upstream", "http://127.0.0.1:1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit when full crawl not explicit, got output:\n%s", string(out))
	}
	if !strings.Contains(string(out), "Refusing to scan all 65,536 prefixes") {
		t.Fatalf("expected full-crawl guard message, got:\n%s", string(out))
	}
}

func TestVersionAndImportCLI(t *testing.T) {
	if code := run([]string{"version"}); code != 0 {
		t.Fatalf("expected version to return 0, got %d", code)
	}
	if code := run([]string{"import", "--db", filepath.Join(t.TempDir(), "x.sqlite")}); code == 0 {
		t.Fatal("expected import without input path to fail")
	}
}
