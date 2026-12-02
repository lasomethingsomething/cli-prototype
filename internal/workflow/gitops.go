package workflow

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// DeployResult contains the result of a GitOps deployment
type DeployResult struct {
	Error              error
	Deployed           bool   // True if a new commit was created and pushed
	Ready              bool   // True if InferenceService reached Ready
	PredictionVerified bool   // True if a prediction was successfully served
	ManifestGenerated  string // Path to generated manifest file, if any (non-empty means it was generated but not yet committed)
	NewCommit          bool   // True if this deploy run created a new commit
}

// GitOpsProvider defines the interface for GitOps tools like ArgoCD and Flux
type GitOpsProvider interface {
	Name() string
	IsInstalled() bool
	InstallInstructions() string
	Deploy(modelName, repoURL, path, modelPath, runtime, hfModelID string) DeployResult
	SetQuiet(quiet bool)
}

// --- ArgoCD Provider ---

type ArgoCDProvider struct{}

func (a *ArgoCDProvider) Name() string {
	return "argocd"
}

func (a *ArgoCDProvider) IsInstalled() bool {
	return exec.Command("argocd", "version").Run() == nil
}

func (a *ArgoCDProvider) InstallInstructions() string {
	return "brew install argoproj/tap/argocd"
}

// SetQuiet is a no-op for ArgoCD (no duplicate output to suppress)
func (a *ArgoCDProvider) SetQuiet(quiet bool) {}

func (a *ArgoCDProvider) Deploy(modelName, repoURL, path, modelPath, runtime, hfModelID string) DeployResult {
	cmd := exec.Command("argocd", "app", "create", modelName, "--repo", repoURL, "--path", path, "--dest-namespace", "default")
	if err := cmd.Run(); err != nil {
		return DeployResult{Error: fmt.Errorf("failed to create ArgoCD application: %v", err)}
	}
	fmt.Printf("Created ArgoCD application: %s\n", modelName)
	// ArgoCD deploy doesn't have the same no-op detection as Flux, so assume deployed
	return DeployResult{Error: nil, Deployed: true, Ready: false}
}

// --- Flux Provider ---

type FluxProvider struct {
	quiet bool
}

func (f *FluxProvider) Name() string {
	return "flux"
}

// SetQuiet suppresses prologue output in Deploy()
func (f *FluxProvider) SetQuiet(quiet bool) {
	f.quiet = quiet
}

func (f *FluxProvider) IsInstalled() bool {
	_, err := exec.LookPath("flux")
	return err == nil
}

func (f *FluxProvider) InstallInstructions() string {
	return "brew install fluxcd/tap/flux"
}

func (f *FluxProvider) Deploy(modelName, repoURL, path, modelPath, runtime, hfModelID string) DeployResult {
	// GitOps: the CLI never touches the cluster directly.
	// It commits the manifest into the Git repo and lets Flux reconcile.

	// 1. Verify the working tree is the target repo
	remote, err := exec.Command("git", "remote", "get-url", "origin").Output()
	if err != nil {
		return DeployResult{Error: fmt.Errorf("not in a git repo: %v", err)}
	}
	remoteURL := strings.TrimSpace(string(remote))

	// Normalize URLs for comparison
	if repoURL != "" {
		if !URLsAreEqual(remoteURL, repoURL) {
			return DeployResult{Error: fmt.Errorf("current repo origin (%s) does not match target (%s)", remoteURL, repoURL)}
		}
	}

	// Get current branch early for later use
	branch, err := GetCurrentGitBranch()
	if err != nil {
		branch = "main"
	}

	// 2. Generate and write the InferenceService manifest FIRST
	// This happens before pre-flight so we can detect if it makes the tree dirty

	// Create inference service config and generate manifest
	inferenceConfig, err := CreateInferenceServiceConfig(
		modelName,
		modelPath,
		repoURL,
		branch,
		runtime,
		hfModelID,
	)
	if err != nil {
		return DeployResult{Error: fmt.Errorf("failed to create inference service config: %v", err)}
	}

	// Write manifest to the specified path
	manifestPath := filepath.Join(path, modelName+".yaml")
	if err := WriteInferenceServiceManifest(inferenceConfig, manifestPath); err != nil {
		return DeployResult{Error: fmt.Errorf("failed to write inference service manifest: %v", err)}
	}
	if !f.quiet {
		fmt.Printf("✓ InferenceService manifest generated: %s\n", manifestPath)
	}

	// Check if the generated manifest file is now dirty
	// If so, return the manifest path so the caller can offer a commit prompt
	statusCmd := exec.Command("git", "status", "--porcelain", manifestPath)
	statusOut, err := statusCmd.Output()
	if err != nil {
		// If we can't check git status, continue with normal flow
		// but return the manifest path so caller knows it was generated
		return DeployResult{
			Error:             nil,
			ManifestGenerated: manifestPath,
			NewCommit:         false,
		}
	}

	// If the manifest file shows up in porcelain output, it's untracked or modified
	// Return the manifest path so the caller can offer a commit prompt
	if len(statusOut) > 0 {
		return DeployResult{
			Error:             nil,
			ManifestGenerated: manifestPath,
			NewCommit:         false,
		}
	}

	// Pre-flight: verify the git remote and working tree state
	fmt.Println("Pre-flight checks:")

	// Check 1: Verify user can push to origin with dry-run
	fmt.Print("  - Verifying push permissions... ")
	if err := verifyGitPushable(remoteURL, branch); err != nil {
		return DeployResult{Error: err}
	}
	fmt.Println("✓")

	// Check 2: Verify working tree is clean
	fmt.Print("  - Verifying clean working tree... ")
	if err := verifyGitWorkingTreeClean(modelPath); err != nil {
		return DeployResult{Error: err}
	}
	fmt.Println("✓")

	// Check 3: Verify local branch is not behind origin; if it is (e.g. the
	// Flux bootstrap pushed mid-wizard), rebase onto origin instead of failing
	fmt.Print("  - Verifying branch is not behind origin... ")
	if err := verifyGitNotBehindOrigin(remoteURL, branch); err != nil {
		if branch == "" {
			branch = "main"
		}
		fmt.Printf("\n  - Behind origin/%s — rebasing automatically... ", branch)
		if out, rerr := exec.Command("git", "rebase", "origin/"+branch).CombinedOutput(); rerr != nil {
			return DeployResult{Error: fmt.Errorf("%v (auto-rebase failed: %s)", err, out)}
		}
	}
	fmt.Println("✓")
	fmt.Println()

	// Check cluster reachability (Flux needs a working cluster to reconcile)
	// Bounded probe: a wedged API server must fail fast, not hang the wizard
	if _, err := runWithTimeout("kubectl", "get", "nodes", "-o", "name"); err != nil {
		return DeployResult{Error: fmt.Errorf("cluster unreachable — is minikube running? (flux installed, cluster unreachable)")}
	}

	// 3. Commit the manifest path
	if path == "" {
		return DeployResult{Error: fmt.Errorf("manifest path is empty; nothing to commit")}
	}
	if out, err := exec.Command("git", "add", path).CombinedOutput(); err != nil {
		return DeployResult{Error: fmt.Errorf("git add %s failed: %s", path, out)}
	}
	commit := exec.Command("git", "commit", "-m", "Deploy model "+modelName+" via wizard")
	commit.Env = append(os.Environ(), "GIT_EDITOR=true")
	commitOut, err := commit.CombinedOutput()
	if err != nil {
		// "nothing to commit" is fine - manifest already committed
		outStr := string(commitOut)
		if !strings.Contains(outStr, "nothing to commit") &&
			!strings.Contains(outStr, "no changes added") {
			return DeployResult{Error: fmt.Errorf("git commit failed: %s", outStr)}
		}
	}

	// Check if commit actually created a new commit
	hasNewCommit := !strings.Contains(string(commitOut), "nothing to commit") &&
		!strings.Contains(string(commitOut), "no changes added")

	if hasNewCommit {
		fmt.Printf("✓ Committed manifest to git\n")
	} else {
		fmt.Printf("⚠ Manifest already committed (no new commit)\n")
	}

	// 4. Push to remote. Fetch + rebase first so a remote that moved ahead
	// mid-wizard (e.g. the Flux bootstrap's own push) does not reject us.
	if branch == "" {
		branch = "main"
	}
	if out, err := exec.Command("git", "fetch", "origin").CombinedOutput(); err != nil {
		return DeployResult{Error: fmt.Errorf("git fetch failed: %s", out)}
	}
	if out, err := exec.Command("git", "rebase", "origin/"+branch).CombinedOutput(); err != nil {
		return DeployResult{Error: fmt.Errorf("git rebase onto origin/%s failed (resolve manually): %s", branch, out)}
	}
	pushOut, err := exec.Command("git", "push").CombinedOutput()
	if err != nil {
		return DeployResult{Error: fmt.Errorf("git push failed: %s", pushOut)}
	}
	if hasNewCommit {
		fmt.Printf("✓ Pushed to git repository\n")
	} else {
		fmt.Printf("⚠ Already up to date, nothing to push\n")
	}

	// 5. Verify push was successful by checking exit code (already done above)
	// We already checked push exit code - if we're here, push succeeded

	// 6. Trigger Flux reconciliation
	// Only reconcile if there was a new commit
	if hasNewCommit {
		// First, reconcile the source
		reconcileSource := exec.Command("flux", "reconcile", "source", "flux-system")
		reconcileOut, err := reconcileSource.CombinedOutput()
		if err != nil {
			fmt.Printf("Warning: failed to reconcile Flux source: %v\n%s\n", err, reconcileOut)
			// Continue - Flux will still pick up changes on its next interval
		} else {
			fmt.Printf("✓ Flux source reconciled\n")
			// Check for "applied revision" in output
			if strings.Contains(string(reconcileOut), "applied revision") {
				fmt.Printf("  ✓ New revision applied\n")
			}
		}

		// 7. Reconcile the kustomization for models namespace
		// The kustomization "models" is in the flux-system namespace and watches clusters/minikube/apps/
		reconcileKustomization := exec.Command("flux", "reconcile", "kustomization", "models", "-n", "flux-system", "--with-source")
		kustOut, err := reconcileKustomization.CombinedOutput()
		if err != nil {
			fmt.Printf("Warning: failed to reconcile kustomization: %v\n%s\n", err, kustOut)
			// Continue - Flux will still reconcile on its next interval
		} else {
			fmt.Printf("✓ Flux kustomization reconciled\n")
			if strings.Contains(string(kustOut), "applied revision") {
				fmt.Printf("  ✓ New revision applied to kustomization\n")
			}
		}
	} else {
		fmt.Printf("⚠ Skipping Flux reconciliation (no new commit to deploy)\n")
	}

	// 8. Poll for InferenceService to reach READY=True
	fmt.Printf("Waiting for InferenceService to become ready...\n")
	ready := true
	if err := WaitForInferenceServiceReady(modelName, inferenceConfig.Namespace); err != nil {
		// Don't return error - deployment may have happened but Ready not reached yet
		// Provide specific messaging for LLM runtime on CPU-only clusters
		if runtime == "kserve-huggingfaceserver" {
			fmt.Printf("⚠ InferenceService did not reach Ready state: %v\n", err)
			fmt.Printf("  Note: vLLM serving requires GPU nodes and significant memory. This CPU-only cluster may not have sufficient resources.\n")
		} else {
			fmt.Printf("⚠ InferenceService did not reach Ready state: %v\n", err)
		}
		ready = false
		return DeployResult{
			Error:              nil,
			Deployed:           hasNewCommit,
			Ready:              ready,
			PredictionVerified: false,
			NewCommit:          hasNewCommit,
		}
	} else {
		fmt.Printf("✓ InferenceService '%s' in namespace '%s' is Ready\n", modelName, inferenceConfig.Namespace)
	}

	// 9. Verify prediction if the service is Ready
	predictionVerified := false
	if ready {
		fmt.Printf("Verifying prediction...\n")
		predOk, predResult, predErr := VerifyInferenceServicePrediction(modelName, modelPath, inferenceConfig.Namespace)
		if predErr == nil && predOk {
			fmt.Printf("✓ Prediction served: %s\n", predResult)
			predictionVerified = true
		} else if predErr != nil && predErr.Error() == "prediction verification skipped: no sample payload known for this model" {
			// Deliberate skip, not a failure
			fmt.Printf("⚠ Prediction verification skipped: no sample payload known for this model\n")
		} else {
			// Don't fail the deployment, just note it
			fmt.Printf("⚠ Ready but couldn't verify a prediction automatically — the predictor may still be starting\n")
		}
	}

	return DeployResult{
		Error:              nil,
		Deployed:           hasNewCommit,
		Ready:              ready,
		PredictionVerified: predictionVerified,
		NewCommit:          hasNewCommit,
	}
}

// WaitForInferenceServiceReady polls kubectl until the InferenceService is ready or timeout
func WaitForInferenceServiceReady(name, namespace string) error {
	const maxAttempts = 30
	const waitInterval = 5 * time.Second

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		cmd := exec.Command("kubectl", "get", "inferenceservice", name, "-n", namespace, "-o", "jsonpath={.status.conditions[?(@.type==\"Ready\")].status}")
		output, err := cmd.Output()
		if err != nil {
			// Check if it's just not found yet
			// If error is exit code 1, it might just not be created yet
			fmt.Printf("  Attempt %d/%d: InferenceService not found yet...\n", attempt, maxAttempts)
		} else {
			status := strings.TrimSpace(string(output))
			if status == "True" {
				return nil
			}
			fmt.Printf("  Attempt %d/%d: InferenceService status: %s\n", attempt, maxAttempts, status)
		}

		// Wait before next attempt
		if attempt < maxAttempts {
			time.Sleep(waitInterval)
		}
	}

	return fmt.Errorf("timeout waiting for InferenceService '%s' in namespace '%s' to reach Ready", name, namespace)
}

// stripPodDeletionNotice removes kubectl's "pod deleted" notice from output
// kubectl run --rm outputs: pod "<pod-name>" deleted from <namespace>
func stripPodDeletionNotice(output string) string {
	// Known teardown notice patterns from kubectl run --rm
	patterns := []string{
		"pod \"prediction-probe\" deleted from ",
		"pod 'prediction-probe' deleted from ",
	}
	for _, p := range patterns {
		if strings.Contains(output, p) {
			// Remove the pattern and any trailing content
			if idx := strings.Index(output, p); idx != -1 {
				output = strings.TrimSpace(output[:idx])
			}
		}
	}
	return output
}

// getPredictionPayload determines the appropriate payload for prediction verification
// based on the model name and path. Returns the payload and nil error if a payload
// can be determined, or empty string and error if verification should be skipped.
func getPredictionPayload(name, modelPath string) (string, error) {
	// Convention 1: check for sample-request.json in the model directory
	sampleRequestPath := filepath.Join(modelPath, "sample-request.json")
	if content, err := os.ReadFile(sampleRequestPath); err == nil {
		return string(content), nil
	}

	// Convention 2: hardcoded payload for known models (iris)
	// This ensures byte-identical behavior for the iris golden path
	if name == "iris" {
		return `{"instances": [[1.0, 2.0, 3.0, 4.0]]}`, nil
	}

	// Fallback: no payload known for this model
	return "", fmt.Errorf("prediction verification skipped: no sample payload known for this model")
}

// VerifyInferenceServicePrediction runs a test prediction against the InferenceService
// and returns (true, result, nil) if successful. It uses V1 protocol with instances payload,
// service DNS without port (ClusterIP on 80), and handles predictor bind race
// with retries up to ~90s. The result is the parsed prediction output.
//
// Payload selection:
// 1. If sample-request.json exists in modelPath, use it verbatim
// 2. If model name is "iris", use the hardcoded 4-feature payload (for byte-identical behavior)
// 3. Otherwise, return error to skip verification
func VerifyInferenceServicePrediction(name, modelPath, namespace string) (bool, string, error) {
	const maxAttempts = 18
	const waitInterval = 5 * time.Second

	// Determine payload based on model
	payload, err := getPredictionPayload(name, modelPath)
	if err != nil {
		return false, "", err
	}

	predictorService := name + "-predictor"
	predictURL := fmt.Sprintf("http://%s.%s.svc.cluster.local/v1/models/%s:predict", predictorService, namespace, name)

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		// Use kubectl run with curl image to test the prediction
		// -i: attach (keep STDIN open, required for --rm to wait for completion)
		// --rm: delete pod when it exits
		// --restart=Never: don't restart on failure
		curlCmd := exec.Command("kubectl", "run", "prediction-probe",
			"--image=curlimages/curl",
			"--restart=Never",
			"-n", namespace,
			"-i", "--rm",
			"--",
			"curl", "-s", "-X", "POST",
			predictURL,
			"-H", "Content-Type: application/json",
			"-d", payload)

		output, err := curlCmd.CombinedOutput()
		if err == nil {
			outputStr := strings.TrimSpace(string(output))
			// Strip kubectl pod deletion notice from output
			// kubectl run --rm outputs "pod <name> deleted from <namespace>" to stderr
			cleanOutput := stripPodDeletionNotice(outputStr)
			// Check if we got a valid response (contains predictions or similar)
			// A valid prediction response typically contains "predictions" field
			if cleanOutput != "" && !strings.Contains(cleanOutput, "error") && !strings.Contains(cleanOutput, "Error") && !strings.Contains(cleanOutput, "404") && !strings.Contains(cleanOutput, "connection refused") {
				return true, cleanOutput, nil
			}
		}

		if attempt < maxAttempts {
			time.Sleep(waitInterval)
		}
	}

	return false, "", fmt.Errorf("predictor not responding or prediction failed")
}

// Ingredient describes a cluster component that the Git repo provides.
type Ingredient struct {
	Name        string
	Description string
	Present     bool
}

// GetGitOpsProvider returns the GitOps provider for an option name from
// GitOpsOptions. "argo" is an accepted alias for "argocd".
func GetGitOpsProvider(name string) (GitOpsProvider, error) {
	switch name {
	case "argo", "argocd":
		return &ArgoCDProvider{}, nil
	case "flux":
		return &FluxProvider{}, nil
	default:
		return nil, fmt.Errorf("unknown GitOps provider: %s (supported: argocd, flux)", name)
	}
}

// DetectIngredients checks which infrastructure components the cluster
// already runs, so the wizard can select instead of install.
func DetectIngredients() []Ingredient {
	type spec struct {
		name, desc, deployment string
	}
	known := []spec{
		{"kserve", "model serving operator", "kserve-controller-manager"},
		{"cert-manager", "TLS certificates", "cert-manager"},
		{"metrics-server", "resource metrics / HPA", "metrics-server"},
	}

	// Deployments tell us what actually runs, regardless of which
	// Kustomization installed it.
	out, err := exec.Command("kubectl", "get", "deployments", "-A", "-o", "name").CombinedOutput()
	text := strings.ToLower(string(out))

	ings := make([]Ingredient, 0, len(known)+1)
	for _, k := range known {
		ings = append(ings, Ingredient{
			Name:        k.name,
			Description: k.desc,
			Present:     err == nil && strings.Contains(text, k.deployment),
		})
	}

	// Flux itself: first check if binary is installed (on PATH)
	// This distinguishes between "flux not installed" vs "flux installed but cluster unreachable"
	_, fluxBinaryErr := exec.LookPath("flux")
	fluxPresent := false

	// If flux binary is not installed, don't try to query the cluster
	if fluxBinaryErr == nil {
		// Flux binary is installed, now check if it's actually running in the cluster
		// Use kubectl against the CRD for reliable JSON output (flux get has no -o flag)
		kubectlOut, kubectlErr := exec.Command("kubectl", "get", "kustomizations.kustomize.toolkit.fluxcd.io", "-n", "flux-system", "-o", "json").CombinedOutput()
		if kubectlErr == nil {
			// Parse JSON output to find flux-system kustomization with Ready=True
			var list struct {
				Items []struct {
					Metadata struct {
						Name string `json:"name"`
					} `json:"metadata"`
					Status struct {
						Conditions []struct {
							Type   string `json:"type"`
							Status string `json:"status"`
						} `json:"conditions"`
					} `json:"status"`
				} `json:"items"`
			}
			if err := json.Unmarshal(kubectlOut, &list); err == nil {
				for _, item := range list.Items {
					if item.Metadata.Name == "flux-system" {
						for _, cond := range item.Status.Conditions {
							if cond.Type == "Ready" && cond.Status == "True" {
								fluxPresent = true
								break
							}
						}
						break
					}
				}
			}
		}
		// If kubectl query failed while flux binary is present, flux is installed but cluster unreachable
		// We still mark it as not Present in the cluster, but the binary is on PATH
	}
	// If flux binary is not on PATH, fluxPresent remains false

	ings = append(ings, Ingredient{Name: "flux", Description: "GitOps agent", Present: fluxPresent})
	return ings
}

// verifyGitPushable performs a dry-run push to verify the user can push to the remote
func verifyGitPushable(remoteURL, branch string) error {
	// Normalize the remote URL for display
	displayURL := remoteURL
	if strings.HasPrefix(displayURL, "git@") {
		displayURL = strings.Replace(displayURL, "git@", "ssh://git@", 1)
	}

	// Try dry-run push to check permissions
	dryRunCmd := exec.Command("git", "push", "--dry-run", "origin", branch)
	output, err := dryRunCmd.CombinedOutput()
	if err != nil {
		outputStr := string(output)
		// Check for common error messages
		if strings.Contains(outputStr, "permission denied") ||
			strings.Contains(outputStr, "authentication failed") ||
			strings.Contains(outputStr, "no push access") {
			// Provide actionable hints based on the error
			// If it looks like an auth issue, point to SSH key check
			if strings.Contains(outputStr, "authentication failed") || strings.Contains(outputStr, "Permission denied (publickey)") {
				return fmt.Errorf("no push permission to %s. Check SSH keys with: model-cli doctor. Git error: %s", displayURL, outputStr)
			}
			// For permission denied, suggest it might be an upstream repo that needs forking
			return fmt.Errorf("cannot push to %s. If this is an upstream repository, fork it first: gh repo fork --remote, or manually fork and add your fork as 'origin'. Check SSH keys with: model-cli doctor. Git error: %s", displayURL, outputStr)
		}
		return fmt.Errorf("git push dry-run failed for %s: %s", displayURL, outputStr)
	}
	return nil
}

// isInsideModelPath checks if a git status --porcelain line's path is inside modelPath.
// Git porcelain format: "<status> <path>" where status is 1-2 chars (e.g., "??", " M", "A ").
// Handles both file forms (M models/iskipped/model.joblib) and untracked dir forms (?? models/iskipped/).
// Both sides are normalized with filepath.Clean before comparing.
func isInsideModelPath(statusLine, modelPath string) bool {
	if modelPath == "" {
		return false
	}

	// Use Fields to split by whitespace - porcelain format is: <status1><status2> <path>
	// Fields splits on any whitespace, so the path is everything after the first whitespace
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		return false
	}

	// The path is the second field and everything after (rejoin in case path has spaces)
	pathFromGit := strings.Join(fields[1:], " ")
	if pathFromGit == "" {
		return false
	}

	// Normalize both paths: Clean handles ./ prefix and trailing slashes
	cleanPath := filepath.Clean(pathFromGit)
	cleanModelPath := filepath.Clean(modelPath)

	// Ensure model path ends with separator for prefix matching
	// filepath.Clean removes trailing slashes, so we need to add it back
	if !strings.HasSuffix(cleanModelPath, string(filepath.Separator)) {
		cleanModelPath += string(filepath.Separator)
	}

	// Check if cleanPath starts with cleanModelPath (which now has trailing separator)
	// or if it exactly matches the model path (without trailing separator)
	return strings.HasPrefix(cleanPath, cleanModelPath) ||
		cleanPath == strings.TrimSuffix(cleanModelPath, string(filepath.Separator))
}

// verifyGitWorkingTreeClean checks if the working tree is clean
func verifyGitWorkingTreeClean(modelPath string) error {
	// Check for uncommitted changes
	statusCmd := exec.Command("git", "status", "--porcelain")
	output, err := statusCmd.Output()
	if err != nil {
		return fmt.Errorf("failed to check git status: %v", err)
	}

	// If there's any output, the working tree is not clean
	if len(output) > 0 {
		// Parse the output to get file names
		lines := strings.Split(strings.TrimSpace(string(output)), "\n")
		var dirtyFiles []string
		var modelDirFiles []string
		for _, line := range lines {
			if len(line) > 0 {
				dirtyFiles = append(dirtyFiles, line)
				// Check if this file is inside the model directory
				if isInsideModelPath(line, modelPath) {
					modelDirFiles = append(modelDirFiles, line)
				}
			}
		}
		if len(dirtyFiles) > 0 {
			// If there are model directory files, show model-specific message
			if len(modelDirFiles) > 0 {
				return fmt.Errorf("working tree is not clean. Your model files aren't committed yet — GitOps deploys from Git, so commit them first:\n  %s\nFix: git add %s && git commit -m \"Add %s\"",
					strings.Join(modelDirFiles, "\n  "), modelPath, filepath.Base(modelPath))
			}
			// Otherwise show generic message (without "or stash" for model dir case)
			return fmt.Errorf("working tree is not clean. Commit changes first:\n  %s", strings.Join(dirtyFiles, "\n  "))
		}
	}
	return nil
}

// verifyGitNotBehindOrigin checks if the local branch is behind origin
func verifyGitNotBehindOrigin(remoteURL, branch string) error {
	// Fetch from origin first
	fetchCmd := exec.Command("git", "fetch", "origin")
	if err := fetchCmd.Run(); err != nil {
		return fmt.Errorf("failed to fetch from origin: %v", err)
	}

	// Check if local branch is behind origin
	// git rev-list HEAD..origin/branch --count will return >0 if behind
	localBranch := branch
	if localBranch == "" {
		localBranch = "HEAD"
	}

	// Use merge-base to check if we're behind
	mergeBaseCmd := exec.Command("git", "merge-base", localBranch, "origin/"+branch)
	mergeBaseOut, err := mergeBaseCmd.Output()
	if err != nil {
		// If origin/branch doesn't exist, try without origin/
		mergeBaseCmd = exec.Command("git", "merge-base", localBranch, branch)
		mergeBaseOut, err = mergeBaseCmd.Output()
		if err != nil {
			return fmt.Errorf("failed to determine branch relationship: %v", err)
		}
	}

	// Check if HEAD is an ancestor of origin/branch (meaning we're behind)
	// git rev-list mergeBase..origin/branch --count
	originRef := "origin/" + branch
	revListCmd := exec.Command("git", "rev-list", string(mergeBaseOut)+".."+originRef, "--count")
	countOut, err := revListCmd.Output()
	if err != nil {
		// Try without origin/ prefix
		revListCmd = exec.Command("git", "rev-list", string(mergeBaseOut)+".."+branch, "--count")
		countOut, err = revListCmd.Output()
		if err != nil {
			// If we can't determine, assume it's ok (might be first push)
			return nil
		}
	}

	count := strings.TrimSpace(string(countOut))
	if count != "0" {
		return fmt.Errorf("local branch is behind origin/%s. Run 'git pull' first to fast-forward", branch)
	}

	return nil
}
