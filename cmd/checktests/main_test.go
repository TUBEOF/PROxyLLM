package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAllow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "allow.txt")
	body := "# comment\n\ninternal/provider/x/x_test.go | provider removed by ADR-099\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadAllow(path)
	if err != nil {
		t.Fatalf("loadAllow: %v", err)
	}
	if got["internal/provider/x/x_test.go"] != "provider removed by ADR-099" {
		t.Fatalf("allow map = %v", got)
	}

	missing, err := loadAllow(filepath.Join(dir, "absent.txt"))
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing file = %v, %v; want empty map, nil", missing, err)
	}
}

func TestLoadAllowRejectsUnexplainedRemoval(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "allow.txt")
	if err := os.WriteFile(path, []byte("internal/provider/x/x_test.go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAllow(path); err == nil {
		t.Fatal("a path without a reason must be rejected")
	}
}

func TestFilterDeletions(t *testing.T) {
	allow := map[string]string{"internal/provider/x/x_test.go": "ADR-099"}
	var findings []finding
	allowed := filterDeletions([]string{
		"internal/provider/x/x_test.go",
		"internal/provider/y/y_test.go",
		"internal/provider/x/x.go",
	}, allow, &findings)

	if len(allowed) != 1 || allowed[0].file != "internal/provider/x/x_test.go" {
		t.Fatalf("allowed = %v, want the declared test file", allowed)
	}
	if len(findings) != 1 || findings[0].file != "internal/provider/y/y_test.go" {
		t.Fatalf("findings = %v, want only the undeclared test file", findings)
	}
}

func TestCompareFileStillFailsOnNewSkip(t *testing.T) {
	before := "func TestX(t *testing.T) {\n\tt.Errorf(\"x\")\n}\n"
	after := "func TestX(t *testing.T) {\n\tt.Skip(\"later\")\n\tt.Errorf(\"x\")\n}\n"
	findings, _ := compareFile("internal/x/x_test.go", before, after)
	if len(findings) != 1 || findings[0].detail != "a skip was added" {
		t.Fatalf("findings = %v, want the added skip", findings)
	}
}

// A check routed through a helper still states a fact. Removing one must be
// caught even though no t.Error line changed.
func TestCompareFileCountsHelperAssertions(t *testing.T) {
	before := "func TestX(t *testing.T) {\n\tassertStatus(t, rr, 200)\n\tassertStatus(t, rr, 404)\n}\n"
	after := "func TestX(t *testing.T) {\n\tassertStatus(t, rr, 200)\n}\n"
	findings, _ := compareFile("internal/server/webui/adminapi_test.go", before, after)
	if len(findings) != 1 || findings[0].detail != "assertions went from 2 to 1" {
		t.Fatalf("findings = %v, want the dropped helper assertion", findings)
	}
}

// Deleting a whole helper-only test function is a reduction too, even when the
// remaining tests keep every t.* call they had.
func TestCompareFileDetectsDeletedHelperOnlyTest(t *testing.T) {
	before := "func TestAdminMutations_CSRFAndContentTypeEnforced(t *testing.T) {\n" +
		"\tassertStatus(t, rr, 403)\n\tassertStatus(t, rr, 415)\n}\n\n" +
		"func TestOther(t *testing.T) {\n\tassertStatus(t, rr, 200)\n}\n"
	after := "func TestOther(t *testing.T) {\n\tassertStatus(t, rr, 200)\n}\n"
	findings, _ := compareFile("internal/server/webui/adminapi_test.go", before, after)
	if len(findings) != 1 || findings[0].detail != "assertions went from 3 to 1" {
		t.Fatalf("findings = %v, want the deleted function's assertions counted", findings)
	}
}

// Replacing a t.Skip with a bare return must not look like a passing test.
func TestCompareFileDetectsReturnInsteadOfSkip(t *testing.T) {
	before := "func TestX(t *testing.T) {\n\tt.Skip(\"needs a provider key\")\n\tt.Errorf(\"x\")\n}\n"
	after := "func TestX(t *testing.T) {\n\treturn\n}\n"
	findings, _ := compareFile("internal/x/x_test.go", before, after)
	var got string
	for _, f := range findings {
		got += f.detail + "\n"
	}
	if !strings.Contains(got, "test function starts with return: TestX") {
		t.Fatalf("findings = %v, want the bare return reported", findings)
	}
}

// A setup helper (openStore(t), newEnv(t)) is bookkeeping, not a check: its
// removal is not erosion and must not trip the report.
func TestCompareFile_IgnoresRemovedSetupHelper(t *testing.T) {
	before := "func TestX(t *testing.T) {\n\tstore := openStore(t)\n\tstore := newEnv(t)\n\tassertStatus(t, rr, 200)\n}\n"
	after := "func TestX(t *testing.T) {\n\tstore := openStore(t)\n\tassertStatus(t, rr, 200)\n}\n"
	findings, _ := compareFile("internal/server/webui/adminapi_test.go", before, after)
	for _, f := range findings {
		if strings.Contains(f.detail, "assertions went from") {
			t.Fatalf("a removed setup helper was counted as erosion: %v", findings)
		}
	}
}

// A helper whose NAME carries the check (must*/require*) counts even without
// being on the fixed list.
func TestCompareFile_CatchesRemovedMustHelper(t *testing.T) {
	before := "func TestX(t *testing.T) {\n\tmustDecode(t, b)\n\tassertStatus(t, rr, 200)\n}\n"
	after := "func TestX(t *testing.T) {\n\tassertStatus(t, rr, 200)\n}\n"
	findings, _ := compareFile("internal/server/webui/adminapi_test.go", before, after)
	found := false
	for _, f := range findings {
		if strings.Contains(f.detail, "assertions went from 2 to 1") {
			found = true
		}
	}
	if !found {
		t.Fatalf("a removed must-helper was not counted: %v", findings)
	}
}
