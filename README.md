# Model CLI

**Your tour guide through the CNCF's "[Cloud Native and OCI Compliant Inner-Loop Tooling & Packaging for AI Engineers](https://github.com/cncf/toc/issues/1740)" initiative.**

## What is this, in plain words?

A trained ML model is a folder of files. Moving it safely from your laptop to production requires packaging, security checks, publishing, and deployment. Specialized tools in the CNCF ecosystem already handle each task.

Model CLI is a thin orchestrator that guides you through the inner- to outer-loop journey, collecting the needed details and letting you choose an appropriate tool for each task.

## What happens along the way

The wizard drives seven steps, calling established CNCF tools on your PATH. Nothing is bundled.
   Step | What happens | Tools |
 |------|--------------|-------|
 | 1. Package | Collects model details, writes `manifest.json` with CNCF AI annotations | model CLI |
 | 2. Generate SBOM & MOF | Generates SBOM and MOF metadata | Syft, model CLI |
 | 3. Sign | Demonstrates signing (labeled "simulated") | Cosign or Notation |
 | 4. Publish | Pushes the OCI artifact to your registry | ORAS, Podman |
 | 5. GitOps deploy | Renders `InferenceService` manifest, commits, pushes, reconciles until Ready | git, Flux, kubectl, KServe |
 | 6. Cluster audit | Checks deployed workload against declared annotations | kubectl |
 | 7. Verify | Runs a real in-cluster prediction → `✓ Prediction served` | kubectl |

`doctor` checks these tools up front (`--fix` installs missing ones); `setup` stands up minikube, the registry, and the Flux cluster.

## System Requirements

macOS + Homebrew; run `model-cli doctor --fix`

> **Note:** The wizard pushes to your current Git repository. Ensure you own the repo or are working in a fork. The Git push uses your normal git credentials (SSH key or gh credential helper); the Flux bootstrap automatically uses token auth (`gh auth token` or `GITHUB_TOKEN`), since the flux CLI's SSH stack cannot read the macOS Keychain.

## Quickstart (the golden path)

This is the recommended path. Each command does one thing:

```bash
# 1. Install the CLI — one line, picks the right architecture (Apple Silicon or
#    Intel), works from any directory, and installs straight into /usr/local/bin
#    (already on PATH). Re-running it is safe; the release tag is immutable.
curl -sL "https://github.com/lasomethingsomething/cli-prototype/releases/download/v0.1.6/model-cli_0.1.6_darwin_$(uname -m | sed 's/x86_64/amd64/').tar.gz" | tar xz -C /usr/local/bin

# Verify the install
model-cli version   # -> model-cli 0.1.6

# 2. Install missing tools and verify your environment
model-cli doctor --fix

# 3. Fork this repo on GitHub, then clone your fork and enter it
git clone ssh://git@github.com/your-username/cli-prototype.git
cd cli-prototype

# 4. Set up a Flux-managed minikube cluster with all dependencies (one-shot, ~10 minutes)
model-cli setup --yes

# 5. Package, publish, and deploy the sample iris model
model-cli wizard
```

On a cold start, `model-cli setup --yes` automatically starts minikube, installs Flux, bootstraps the cluster, and waits for all components to be ready. You will see a brief pause (~60s) when the cert-manager webhook race fires; the tool auto-recovers with a flux reconcile and continues — this is expected behavior, not a failure. The wizard's Step 5 does the same when it sets up the cluster itself, and bootstraps Flux with token auth automatically (no SSH key needed for bootstrap on macOS).

The wizard finishes by running a real in-cluster prediction automatically and prints `✓ Prediction served: ...`. On a first deployment the recap reports `✓ Deployed with flux (prediction verified)`; on a re-run where everything is already deployed, it honestly notes `⚠ Already deployed with flux (no changes, prediction verified)`. The signing and verification steps in the wizard are labeled as "simulated" — this is intentional and honest.

The wizard's defaults are the golden path: pressing Enter at every prompt on the sample iris model completes a real package → publish → GitOps deploy → verified prediction. The sample iris is auto-detected from the working directory, the enclosing git repo, or the binary's directory, so the Step 1 defaults (`iris`, the sample path, `test-model/iris`) are offered no matter where you launch the wizard from. Step 5 defaults are also pre-filled: minikube setup = Yes, Flux bootstrap = Yes, 4 CPUs, 6g memory, sync path `./clusters/minikube`, repo URL = the clone's `origin` — and Flux bootstrap uses token auth (`gh`/`GITHUB_TOKEN`) automatically on macOS. When the wizard finishes, the recap prints copy-paste-ready commands to inspect the manifest (`jq . models/iris/manifest.json`, `oras manifest fetch <registry>/<artifact>:latest --pretty`) and to watch the deployment (`kubectl get inferenceservice <model> -n models`, `flux get kustomizations -n flux-system`).

## Manual setup (optional)

If you prefer to set up the environment manually instead of using `model-cli setup --yes`:

```bash
# Start minikube (use Docker driver on macOS)
minikube start --driver=docker --cpus=4 --memory=6g

# Start a local registry
podman run -d --rm --name model-cli-registry -p 5000:5000 registry:2

# Bootstrap Flux (token auth recommended)
GITHUB_TOKEN=$(gh auth token) flux bootstrap git --url=https://github.com/your-username/cli-prototype.git --branch=main --path=./clusters/minikube --token-auth
Note: token auth (--token-auth) is the more reliable bootstrap path on macOS; the flux CLI's built-in SSH stack does not use the macOS Keychain.

# Wait for convergence
kubectl wait --for=condition=Ready kustomization/models -n flux-system --timeout=300s
```

## Clusterless Quick Tour (5 minutes)

Try the complete local package, harden, compliance, and publish flow with a plain text file. No cluster required.

```bash
mkdir -p ~/test-model
echo "test" > ~/test-model/model.txt
model-cli wizard
```

Key answers: accept the defaults or type your own values (if the sample iris is detected — from the cwd, an enclosing git repo, or the binary's directory — its defaults are pre-filled; otherwise you'll type them). At the cluster prompt, answer No (the default is Yes) — phases 5-7 run as guided simulations.

The test creates these local files:
- `~/test-model/manifest.json` - an OCI manifest carrying CNCF AI Interoperability Profile, SBOM format, and MOF annotations
- `~/test-model/sbom.spdx-json` - the SBOM
- `~/test-model/mof.json` - the MOF metadata

## Bring your own model

Put your trained model files in a directory, e.g. `models/mymodel/`.

Commit them:
```bash
git add models/mymodel && git commit -m "Add mymodel"
```
The wizard deploys through Flux GitOps, so your model must be in Git; the wizard pushes its deploy commit on top.

Run `model-cli wizard`, and at Step 1 type your own values (the iris defaults only apply when the bundled sample model is detected; for your own model there are no defaults to accept).

Prediction verification: if your model accepts V1 instances requests, add `models/mymodel/sample-request.json` containing a sample request, e.g. `{"instances": [[5.1, 3.5, 1.4, 0.2]]}` adapted to your model's input shape. The wizard uses it verbatim to verify a real prediction.

If no sample request exists: the wizard skips verification honestly with `⚠ Prediction verification skipped: no sample payload known for this model` — the deployment still succeeds, verification is just not claimed.

## Known limitations

- The GitOps step assumes a clean git working copy (see Bring your own model). Generated files are gitignored but some metadata may not be fully deterministic yet.
- The sklearn predictor serves the V1 protocol; V2-style `inputs` payloads are rejected.
- Annotation conventions and model metadata are evolving as part of the CNCF AI inner-loop initiative #1740.

## Telemetry

Telemetry is opt-in and off by default. Set `MODEL_CLI_OTEL_ENDPOINT` to any OTLP endpoint to enable it. The canonical form is a bare host and port, for example:

```bash
MODEL_CLI_OTEL_ENDPOINT=localhost:4318 ./model-cli doctor
```

`http://` and `https://` prefixed URLs are also accepted.

The CLI collects one span plus a run counter and a duration histogram per command. Both metrics are labeled with `command` (the command name) and `exit` (one of `ok`, `error`, or `cancelled`). Resource attributes are limited to `service.name` and `service.version`; no personal data, arguments, or file paths are included. Telemetry is only collected when the environment variable is set.

If the endpoint value is set but unparseable, a single warning line is printed to stderr and the CLI runs with telemetry disabled. If the endpoint is parseable but unreachable, a single export-failure line is printed at exit. Telemetry never changes exit codes.

Data can be checked in any OTLP receiver such as an OpenTelemetry Collector's debug exporter.

## Documentation

- [Command Reference](docs/command-reference.md)
- [Concepts and Glossary](docs/concepts-and-glossary.md)
- [Architecture](docs/architecture.md)
- [TUI Guide](docs/tui.md)
- [Resources](docs/resources.md)
- [Contributing](CONTRIBUTING.md)
