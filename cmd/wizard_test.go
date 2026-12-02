package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lasomethingsomething/cli-prototype/internal/workflow"
)

func TestExpandHomePath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir() error = %v", err)
	}

	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "home", path: "~", want: home},
		{name: "home child", path: "~/test-model", want: filepath.Join(home, "test-model")},
		{name: "relative", path: "./models/test", want: "./models/test"},
		{name: "absolute", path: "/tmp/test-model", want: "/tmp/test-model"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := expandHomePath(test.path)
			if err != nil {
				t.Fatalf("expandHomePath(%q) error = %v", test.path, err)
			}
			if got != test.want {
				t.Errorf("expandHomePath(%q) = %q, want %q", test.path, got, test.want)
			}
		})
	}
}

func TestBuildSummaryLines_AllSucceeded(t *testing.T) {
	r := wizardResult{
		packageSucceeded:   true,
		checkSucceeded:     true,
		signSucceeded:      true,
		verifySucceeded:    true,
		publishSucceeded:   true,
		publishDestination: "ghcr.io/my-org",
		deploySucceeded:    true,
		modelName:          "phi-4-mini",
		signer:             "sigstore",
		gitOps:             "argo",
	}
	lines := buildSummaryLines(r)
	checks := []string{"✓ Packaged", "✓ Compliance check passed", "✓ Signed with sigstore", "✓ Verified", "✓ Published to ghcr.io/my-org", "✓ Deployed"}
	for i, want := range checks {
		if i >= len(lines) {
			t.Fatalf("expected at least %d lines, got %d", i+1, len(lines))
		}
		if !strings.Contains(lines[i], want) {
			t.Errorf("line[%d] = %q, want to contain %q", i, lines[i], want)
		}
	}
}

func TestBuildSummaryLines_SignToolNotInstalled(t *testing.T) {
	r := wizardResult{
		packageSucceeded: true,
		signSucceeded:    false,
		verifySucceeded:  false,
		skipSigning:      false,
		modelName:        "phi-4-mini",
	}
	lines := buildSummaryLines(r)
	found := false
	for _, l := range lines {
		if strings.Contains(l, "⚠") && strings.Contains(l, "not installed") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a warning about tool not installed, got: %v", lines)
	}
}

func TestBuildSummaryLines_SkipSigning(t *testing.T) {
	r := wizardResult{
		packageSucceeded: true,
		skipSigning:      true,
		modelName:        "phi-4-mini",
	}
	lines := buildSummaryLines(r)
	for _, l := range lines {
		if strings.Contains(l, "✓ Signed") || strings.Contains(l, "✓ Verified") {
			t.Errorf("expected no sign/verify success lines when skipSigning=true, got: %q", l)
		}
	}
}

func TestBuildSummaryLines_SkipDeploy(t *testing.T) {
	r := wizardResult{
		packageSucceeded: true,
		signSucceeded:    true,
		verifySucceeded:  true,
		skipDeploy:       true,
		modelName:        "phi-4-mini",
		signer:           "sigstore",
	}
	lines := buildSummaryLines(r)
	found := false
	for _, l := range lines {
		if strings.Contains(l, "⚠") && strings.Contains(l, "deployment") {
			found = true
		}
		if strings.Contains(l, "✓ Deployed") {
			t.Errorf("expected no deploy success line when skipDeploy=true, got: %q", l)
		}
	}
	if !found {
		t.Errorf("expected a skipped-deployment warning, got: %v", lines)
	}
}

func TestWizardCompletionMessage(t *testing.T) {
	if got := wizardCompletionMessage(wizardResult{}); !strings.Contains(got, "local artifact") {
		t.Errorf("local completion message = %q", got)
	}
	// deploySucceeded alone now gives a more honest message (not claiming "ready for production")
	if got := wizardCompletionMessage(wizardResult{deploySucceeded: true}); !strings.Contains(got, "GitOps") {
		t.Errorf("deployed completion message = %q, expected to mention GitOps", got)
	}
	// deployVerified gives the full "ready" message
	if got := wizardCompletionMessage(wizardResult{deployVerified: true}); !strings.Contains(got, "Ready") {
		t.Errorf("verified deployed completion message = %q, expected to mention Ready", got)
	}
	if got := wizardCompletionMessage(wizardResult{publishSucceeded: true}); !strings.Contains(got, "published") {
		t.Errorf("published completion message = %q", got)
	}
}

func TestFindSampleModel(t *testing.T) {
	// Tests run in cmd/, so ./models/iris is absent but the enclosing git
	// repo root contains it — the git-root candidate must find it.
	got := findSampleModel()
	if got == "" {
		t.Fatal("findSampleModel() = \"\", want the repo's models/iris via git root")
	}
	if info, err := os.Stat(got); err != nil || !info.IsDir() {
		t.Errorf("findSampleModel() = %q, not a directory: %v", got, err)
	}
	if filepath.Base(got) != "iris" {
		t.Errorf("findSampleModel() = %q, want .../models/iris", got)
	}
}

func TestWizardManifestInstructions(t *testing.T) {
	result := wizardResult{artifactName: "test:v1", publishSucceeded: true, publishDestination: "localhost:5000"}
	instructions := wizardManifestInstructions("/tmp/test-model", result)
	for _, want := range []string{"jq . /tmp/test-model/manifest.json", "jq .annotations /tmp/test-model/manifest.json", "oras manifest fetch localhost:5000/test:v1 --pretty"} {
		found := false
		for _, instruction := range instructions {
			if strings.Contains(instruction, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("instructions = %v, want %q", instructions, want)
		}
	}

	// Untagged artifact names get :latest appended so the fetch command works
	untagged := wizardManifestInstructions("/tmp/test-model", wizardResult{artifactName: "test-model/iris", publishSucceeded: true, publishDestination: "localhost:5000"})
	foundLatest := false
	for _, instruction := range untagged {
		if strings.Contains(instruction, "oras manifest fetch localhost:5000/test-model/iris:latest --pretty") {
			foundLatest = true
		}
	}
	if !foundLatest {
		t.Errorf("untagged instructions = %v, want :latest appended", untagged)
	}
}

func TestSummarizeManifest(t *testing.T) {
	summary := summarizeManifest(map[string]string{
		workflow.AnnotationArtifactType:    "model",
		workflow.AnnotationPackagingFormat: "oci",
		workflow.AnnotationSBOMFormat:      "spdx-json",
		workflow.AnnotationMOFClass:        "III",
		workflow.AnnotationRuntime:         "vllm",
	})
	for _, want := range []string{"model artifact metadata", "oci packaging", "spdx-json SBOM metadata", "MOF Class III", "vllm runtime requirements"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary = %q, want %q", summary, want)
		}
	}
}
