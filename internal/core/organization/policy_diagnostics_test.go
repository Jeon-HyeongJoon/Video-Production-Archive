package organization

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Requirement: TST-003
func TestClassificationPolicyMismatchIdentifiesTheEditableRule(t *testing.T) {
	const contract = "TestEditableClassificationRulesSelectAndExplainMedia"
	const exampleName = "classification.example.yaml"
	template, err := os.ReadFile(filepath.Join("..", "..", "..", "policies", exampleName))
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Run the actual contract in an isolated copy of its policy directory.
	root := t.TempDir()
	policiesDir := filepath.Join(root, "policies")
	workingDir := filepath.Join(root, "internal", "core", "organization")
	for _, directory := range []string{policiesDir, workingDir} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(policiesDir, "classification-v4.yaml"), []byte(DefaultClassificationYAML()), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		change       map[string]any
		key, outcome string
	}{
		{name: "original"},
		{"merge", map[string]any{"render.vj_mode": "merge_verified"}, "render.vj_mode", "합본1편"},
		{"alias", map[string]any{"clues.vj.literals": []string{}}, "clues.vj.literals", "보류"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := template
			if tc.change != nil {
				data = []byte(editPolicyFixture(t, exampleName, string(template), tc.change))
			}
			if err := os.WriteFile(filepath.Join(policiesDir, exampleName), data, 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), binary, "-test.run=^"+contract+"$", "-test.v")
			cmd.Dir = workingDir
			log, err := cmd.CombinedOutput()
			if tc.change == nil {
				if err != nil || !strings.Contains(string(log), "--- PASS: "+contract) {
					t.Fatalf("original policy should pass %s: %v\n%s", contract, err, log)
				}
				return
			}
			var failure *exec.ExitError
			if !errors.As(err, &failure) || failure.ExitCode() != 1 || !strings.Contains(string(log), "--- FAIL: "+contract) {
				t.Fatalf("changed policy should fail %s: %v\n%s", contract, err, log)
			}
			message := strings.Join(strings.Fields(string(log)), "")
			for _, term := range []string{exampleName, "현장클립", tc.key} {
				if !strings.Contains(message, term) {
					t.Fatalf("policy mismatch did not explain %q\n%s", term, log)
				}
			}
			_, comparison, hasExpected := strings.Cut(message, "기대")
			expected, actual, hasActual := strings.Cut(comparison, "실제")
			if !hasExpected || !hasActual || !strings.Contains(expected, "개별2편") || !strings.Contains(actual, tc.outcome) {
				t.Fatalf("diagnostic should identify expected individual outputs and observed %s\n%s", tc.outcome, log)
			}
		})
	}
}
