package capacity

import (
	"math"
	"strings"
	"testing"
)

// NaN compares false against every bound, so a bare "pct < 0 || pct > 100"
// range check lets it through and the limit it configures is never met. These
// tests pin the fix: NaN and infinities must be rejected, not silently accepted.
func TestValidateRejectsNaN(t *testing.T) {
	cases := map[string]Config{
		"memory": {MemoryPercent: math.NaN()},
		"swap":   {SwapPercent: math.NaN()},
		"cpu":    {CPUPercent: math.NaN()},
		"filesystem": {Filesystems: []FilesystemRule{
			{Path: "/var", MaxPercent: math.NaN()},
		}},
	}
	for name, cfg := range cases {
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: Validate accepted NaN", name)
		}
	}
}

func TestValidateRejectsInfinity(t *testing.T) {
	for _, pct := range []float64{math.Inf(1), math.Inf(-1)} {
		cfg := Config{MemoryPercent: pct}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate accepted memory percent %v", pct)
		}
	}
}

func TestParseFilesystemRulesRejectsNaN(t *testing.T) {
	for _, in := range []string{"/var=NaN", "/var=nan", "/var=Inf", "/var=+Inf"} {
		if _, err := ParseFilesystemRules(in); err == nil {
			t.Errorf("ParseFilesystemRules(%q) accepted a non-finite percent", in)
		}
	}
}

func TestParseFilesystemRulesAcceptsNormalPercent(t *testing.T) {
	rules, err := ParseFilesystemRules("/var=90")
	if err != nil {
		t.Fatalf("ParseFilesystemRules: %v", err)
	}
	if len(rules) != 1 || rules[0].MaxPercent != 90 {
		t.Fatalf("rules = %+v, want one rule at 90%%", rules)
	}
	if !strings.Contains(rules[0].Path, "var") {
		t.Fatalf("rule path = %q", rules[0].Path)
	}
}
