// SPDX-License-Identifier: MIT
package geyserlite

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The cold-cache native build of main is bound by the GitHub-hosted runner's
// 4 vCPU / 16 GiB box, not by our code. These contracts pin the two budgets
// that a flags/timeout edit could silently blow again.
//
// Measured on run 49161709682 (push:main, cold GHA layer caches, Geyser 26.70,
// head 08ff68a5):
//
//	amd64 executable: -Xmx14g (79.7% of the runner) with --parallelism=4
//	  (what `$(nproc)` produced) exhausted the heap 351 s into analysis, while
//	  a healthy cold build of the same tree peaked at 4.66 GB (run 49146941271)
//	  — the demand spike had no bound.
//	arm64: the job's timeout-minutes: 30 cancelled the second native-image
//	  build 18 minutes in. That step rebuilt the executable stage first,
//	  because the `shared` target was based on the stage that produces the ELF.
//
// Consequences of that red run: publish-manifest, smoke and the four runtime
// integration gates were all skipped and the v0.7.8 release refused to publish.
const (
	nativeImageDockerfilePath = "../build/Dockerfile"
	nativeImageFlagsPath      = "../build/flags.sh"
	nativeImageWorkflowPath   = "../.github/workflows/native-image.yml"
	nativeSmokeFixturePath    = "../build/nethernet-smoke/config-image.yml"

	// GitHub-hosted ubuntu-latest / ubuntu-24.04-arm runners.
	nativeRunnerCPUs   = 4
	nativeRunnerMemory = "16g"

	// The builder heap is a ceiling the JVM commits lazily, so it may sit well
	// above the measured peak (~4.7 GB); what it must not do is claim the whole
	// runner and starve the JVM's own non-heap allocations and gcc children.
	nativeMaxHeapShareOfRunner = 0.90

	// Analysis workers. Four workers is what `$(nproc)` produced and what
	// exhausted the heap; the shared-library build already learned this (it
	// runs 2 on arm64 for exactly this reason). Fewer workers is the
	// documented way to bound native-image peak memory.
	nativeMaxParallelism = 2

	// Cold-cache wall clock after the stage split: ~11 min image build plus
	// smoke plus ~12 min shared library on arm64. 30 minutes guillotined that
	// mid-build; keep real headroom instead of a hopeful cap.
	nativeMinTimeoutMinutes = 40
	nativeMaxTimeoutMinutes = 60
)

type dockerStage struct {
	name string
	base string
	body []string
}

func (s dockerStage) text() string { return strings.Join(s.body, "\n") }

// parseDockerStages splits a Dockerfile into its build stages. It deliberately
// ignores comments and blank lines: this file's stages are documented heavily
// and a comment mentioning "FROM" must not invent a stage.
func parseDockerStages(raw string) []dockerStage {
	var stages []dockerStage
	current := -1
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(trimmed), "FROM ") {
			fields := strings.Fields(trimmed)
			stage := dockerStage{base: fields[1]}
			for i, field := range fields {
				if strings.EqualFold(field, "AS") && i+1 < len(fields) {
					stage.name = fields[i+1]
				}
			}
			stages = append(stages, stage)
			current = len(stages) - 1
			continue
		}
		if current >= 0 {
			stages[current].body = append(stages[current].body, trimmed)
		}
	}
	return stages
}

func stageByName(stages []dockerStage, name string) (dockerStage, bool) {
	for _, stage := range stages {
		if stage.name == name {
			return stage, true
		}
	}
	return dockerStage{}, false
}

// nativeExecutableStage is the stage that compiles the standalone ELF.
func nativeExecutableStage(stages []dockerStage) (dockerStage, error) {
	for _, stage := range stages {
		text := stage.text()
		if strings.Contains(text, "native-image") && strings.Contains(text, "-o geyserlite") {
			return stage, nil
		}
	}
	return dockerStage{}, errors.New("no stage runs native-image to produce the geyserlite executable")
}

var (
	parallelismFlag = regexp.MustCompile(`--parallelism=(\S+)`)
	parallelismArg  = regexp.MustCompile(`(?m)^\s*ARG\s+NI_PARALLELISM=(\S+)\s*$`)
	builderHeapFlag = regexp.MustCompile(`NI_BUILD_JVM_XMX:-([0-9]+)g`)
)

// shellSubstituted reports whether a flag value is computed by the shell at
// build time (command substitution) instead of being stated in the file.
func shellSubstituted(value string) bool {
	return strings.Contains(value, "$(") || strings.Contains(value, "`")
}

// validateNativeBuildBudget checks that the executable build cannot ask for
// more analysis workers than the runner was measured to survive, and that the
// shared-library target no longer rebuilds the executable first.
func validateNativeBuildBudget(dockerfile string) error {
	stages := parseDockerStages(dockerfile)
	if len(stages) == 0 {
		return errors.New("Dockerfile declares no build stages")
	}

	executable, err := nativeExecutableStage(stages)
	if err != nil {
		return err
	}

	match := parallelismFlag.FindStringSubmatch(executable.text())
	if match == nil {
		return fmt.Errorf("stage %q runs native-image without an explicit --parallelism: on a %d-CPU runner the default is one worker per core", executable.name, nativeRunnerCPUs)
	}
	workers := match[1]
	switch {
	case shellSubstituted(workers):
		return fmt.Errorf("stage %q sizes --parallelism from a shell command (%q); the runner's core count is not a memory budget", executable.name, workers)
	case strings.Contains(workers, "NI_PARALLELISM"):
		arg := parallelismArg.FindStringSubmatch(dockerfile)
		if arg == nil {
			return fmt.Errorf("stage %q passes --parallelism=%s but no ARG NI_PARALLELISM default declares the bound", executable.name, workers)
		}
		parsed, err := strconv.Atoi(arg[1])
		if err != nil {
			return fmt.Errorf("ARG NI_PARALLELISM=%s is not a number", arg[1])
		}
		if parsed > nativeMaxParallelism || parsed < 1 {
			return fmt.Errorf("ARG NI_PARALLELISM=%d, want 1..%d", parsed, nativeMaxParallelism)
		}
	default:
		parsed, err := strconv.Atoi(workers)
		if err != nil {
			return fmt.Errorf("unrecognised --parallelism value %q", workers)
		}
		if parsed > nativeMaxParallelism {
			return fmt.Errorf("stage %q runs %d native-image workers, want at most %d on a %d GiB runner", executable.name, parsed, nativeMaxParallelism, 16)
		}
	}

	shared, ok := stageByName(stages, "shared-builder")
	if !ok {
		return errors.New("no shared-builder stage compiles the shared library")
	}
	if !strings.Contains(shared.text(), "nativeCompile") {
		return fmt.Errorf("stage %q does not build the native shared library", shared.name)
	}

	// Walk the base chain: the shared library must never inherit a stage that
	// already ran the executable's native-image build. That inheritance is what
	// turned one arm64 job into two cold native-image builds and blew the
	// timeout.
	for base, seen := shared.base, 0; base != "" && seen <= len(stages); seen++ {
		if base == executable.name {
			return fmt.Errorf("stage %q descends from %q, so building the shared library rebuilds the executable first", shared.name, executable.name)
		}
		stage, ok := stageByName(stages, base)
		if !ok {
			break
		}
		base = stage.base
	}

	return nil
}

// validateNativeBuilderHeap keeps the builder heap cap honest against the
// runner's RAM. The cap is a ceiling, not a target: every byte it reserves
// beyond the measured peak is a byte the JVM cannot hand to its own native
// allocations while four analysis workers plus gcc are resident.
func validateNativeBuilderHeap(flags string) error {
	match := builderHeapFlag.FindStringSubmatch(flags)
	if match == nil {
		return errors.New("build/flags.sh declares no NI_BUILD_JVM_XMX default")
	}
	heapGB, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return fmt.Errorf("NI_BUILD_JVM_XMX default %q is not a number of gigabytes", match[1])
	}
	runnerGB, err := strconv.ParseFloat(strings.TrimSuffix(nativeRunnerMemory, "g"), 64)
	if err != nil {
		return fmt.Errorf("unparsable runner memory %q", nativeRunnerMemory)
	}
	if share := heapGB / runnerGB; share > nativeMaxHeapShareOfRunner {
		return fmt.Errorf("builder heap %gg is %.1f%% of the %s runner, want at most %.0f%%",
			heapGB, share*100, nativeRunnerMemory, nativeMaxHeapShareOfRunner*100)
	}
	return nil
}

type nativeImageWorkflow struct {
	Jobs map[string]nativeImageJob `yaml:"jobs"`
}

type nativeImageJob struct {
	Needs          string               `yaml:"needs"`
	If             string               `yaml:"if"`
	RunsOn         string               `yaml:"runs-on"`
	TimeoutMinutes int                  `yaml:"timeout-minutes"`
	Steps          []nativeImageJobStep `yaml:"steps"`
}

type nativeImageJobStep struct {
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]string `yaml:"with"`
}

// nativeIntegrationGates are the runtime gates that must keep gating non-PR
// runs. They exist to prove the just-built artifacts actually serve Bedrock;
// a timeout or cache fix must never buy time by skipping them.
var nativeIntegrationGates = []string{
	"go-integration",
	"rust-integration",
	"go-subprocess-integration",
	"rust-subprocess-integration",
}

func validateNativeImageWorkflow(workflow nativeImageWorkflow) error {
	build, ok := workflow.Jobs["build"]
	if !ok {
		return errors.New("no build job builds the native image")
	}
	switch {
	case build.TimeoutMinutes < nativeMinTimeoutMinutes:
		return fmt.Errorf("build job timeout-minutes=%d, want at least %d: a cold arm64 run needs ~25 min and the 30-minute cap cancelled the second native-image build", build.TimeoutMinutes, nativeMinTimeoutMinutes)
	case build.TimeoutMinutes > nativeMaxTimeoutMinutes:
		return fmt.Errorf("build job timeout-minutes=%d, want at most %d", build.TimeoutMinutes, nativeMaxTimeoutMinutes)
	}

	var sharedSteps int
	for _, step := range build.Steps {
		if !strings.Contains(step.Name, "Build shared library") {
			continue
		}
		sharedSteps++
		if !strings.Contains(step.With["cache-from"], "scope=image-") {
			return fmt.Errorf("shared-library step does not reuse the image-layer cache (cache-from = %q); every archived runner pays for the preparation stage twice", step.With["cache-from"])
		}
	}
	if sharedSteps == 0 {
		return errors.New("build job has no shared-library step")
	}

	for _, name := range nativeIntegrationGates {
		job, ok := workflow.Jobs[name]
		if !ok {
			return fmt.Errorf("runtime gate %q is missing", name)
		}
		if job.Needs != "build" {
			return fmt.Errorf("runtime gate %q needs %q, want build", name, job.Needs)
		}
		if !strings.Contains(job.If, "github.event_name != 'pull_request'") {
			return fmt.Errorf("runtime gate %q is not gated on %q (if: %q)", name, "non-PR runs", job.If)
		}
	}

	for _, name := range []string{"publish-manifest", "smoke"} {
		if _, ok := workflow.Jobs[name]; !ok {
			return fmt.Errorf("job %q is missing", name)
		}
	}

	return validateNativeSmokeFixture(workflow)
}

// validateNativeSmokeFixture proves the manifest smoke feeds the published
// image a config that still opens a RakNet listener. Geyser 26.70 defaults to
// `transport: nethernet`, so the image's auto-generated default config binds no
// RakNet socket and the RakNet MOTD probe can never pass — the reason
// run 49162295731's smoke cells went red on both architectures and the v0.7.8
// release refused to publish.
func validateNativeSmokeFixture(workflow nativeImageWorkflow) error {
	smoke := workflow.Jobs["smoke"]
	for _, step := range smoke.Steps {
		if !strings.Contains(step.Run, "docker run") {
			continue
		}
		if !strings.Contains(step.Run, nativeSmokeFixtureName) {
			return fmt.Errorf("manifest smoke starts the image without the %s fixture; the default config serves NetherNet only", nativeSmokeFixtureName)
		}
		return nil
	}
	return errors.New("smoke job never starts the published image")
}

const nativeSmokeFixtureName = "config-image.yml"

type nativeFixture struct {
	Bedrock struct {
		Address   string `yaml:"address"`
		Port      int    `yaml:"port"`
		Transport string `yaml:"transport"`
	} `yaml:"bedrock"`
}

func validateNativeSmokeFixtureFile(raw string) error {
	var fixture nativeFixture
	if err := yaml.Unmarshal([]byte(raw), &fixture); err != nil {
		return fmt.Errorf("%s is not valid YAML: %w", nativeSmokeFixturePath, err)
	}
	if fixture.Bedrock.Transport != "both" {
		return fmt.Errorf("%s sets bedrock.transport=%q, want both so the RakNet probe has a listener", nativeSmokeFixturePath, fixture.Bedrock.Transport)
	}
	if fixture.Bedrock.Port != 19132 {
		return fmt.Errorf("%s sets bedrock.port=%d, want 19132 to match the published port", nativeSmokeFixturePath, fixture.Bedrock.Port)
	}
	if fixture.Bedrock.Address != "0.0.0.0" {
		return fmt.Errorf("%s sets bedrock.address=%q, want 0.0.0.0 so a port-published container binds every interface", nativeSmokeFixturePath, fixture.Bedrock.Address)
	}
	return nil
}

func readNativeContractFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, checkoutErr := os.Stat("../.git"); errors.Is(checkoutErr, os.ErrNotExist) {
			t.Skipf("%s is unavailable outside a repository checkout", path)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestNativeBuildFitsTheCIRunnerBudget(t *testing.T) {
	dockerfile := readNativeContractFile(t, nativeImageDockerfilePath)
	if err := validateNativeBuildBudget(dockerfile); err != nil {
		t.Fatal(err)
	}
	if err := validateNativeBuilderHeap(readNativeContractFile(t, nativeImageFlagsPath)); err != nil {
		t.Fatal(err)
	}
}

func TestNativeImageWorkflowKeepsColdRunHeadroom(t *testing.T) {
	raw := readNativeContractFile(t, nativeImageWorkflowPath)

	var workflow nativeImageWorkflow
	if err := yaml.Unmarshal([]byte(raw), &workflow); err != nil {
		t.Fatal(err)
	}
	if err := validateNativeImageWorkflow(workflow); err != nil {
		t.Fatal(err)
	}
	if err := validateNativeSmokeFixtureFile(readNativeContractFile(t, nativeSmokeFixturePath)); err != nil {
		t.Fatal(err)
	}
}

func TestNativeBuildBudgetRejectsMutations(t *testing.T) {
	t.Parallel()

	coldBuild := `ARG GRAALVM_IMAGE=ghcr.io/graalvm/native-image-community:25-ol9
ARG NI_PARALLELISM=2
FROM ${GRAALVM_IMAGE} AS prep
RUN ./gradlew :standalone:shadowJar --no-daemon
FROM prep AS builder
ARG NI_PARALLELISM
RUN bash -c 'native-image "${NI_FLAGS_COMMON[@]}" -jar Geyser-Standalone.jar --parallelism=${NI_PARALLELISM} -o geyserlite'
FROM prep AS shared-builder
RUN ./gradlew :geyserlite-native:nativeCompile --no-daemon
`
	if err := validateNativeBuildBudget(coldBuild); err != nil {
		t.Fatalf("baseline should pass: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(string) string
	}{
		{"worker count from the runner's cores", func(s string) string {
			return strings.Replace(s, "--parallelism=${NI_PARALLELISM}", `--parallelism="$(nproc)"`, 1)
		}},
		{"four analysis workers", func(s string) string {
			return strings.Replace(s, "ARG NI_PARALLELISM=2", "ARG NI_PARALLELISM=4", 1)
		}},
		{"no bounded default", func(s string) string {
			return strings.Replace(s, "ARG NI_PARALLELISM=2\n", "", 1)
		}},
		{"implicit worker count", func(s string) string {
			return strings.Replace(s, " --parallelism=${NI_PARALLELISM}", "", 1)
		}},
		{"shared library rebuilds the executable", func(s string) string {
			return strings.Replace(s, "FROM prep AS shared-builder", "FROM builder AS shared-builder", 1)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := validateNativeBuildBudget(tt.mutate(coldBuild)); err == nil {
				t.Fatal("mutation unexpectedly satisfied the native build budget")
			}
		})
	}
}

func TestNativeBuilderHeapRejectsMutations(t *testing.T) {
	t.Parallel()

	baseline := `NI_BUILD_JVM_XMX="${NI_BUILD_JVM_XMX:-14g}"`
	if err := validateNativeBuilderHeap(baseline); err != nil {
		t.Fatalf("baseline should pass: %v", err)
	}

	for name, mutated := range map[string]string{
		"whole runner as heap": `NI_BUILD_JVM_XMX="${NI_BUILD_JVM_XMX:-16g}"`,
		"no bounded default":   `NI_BUILD_JVM_XMX="${NI_BUILD_JVM_XMX}"`,
	} {
		mutated := mutated
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := validateNativeBuilderHeap(mutated); err == nil {
				t.Fatal("mutation unexpectedly satisfied the builder heap contract")
			}
		})
	}
}

func TestNativeImageWorkflowContractRejectsMutations(t *testing.T) {
	t.Parallel()

	baseline := nativeImageWorkflow{Jobs: map[string]nativeImageJob{
		"build": {
			TimeoutMinutes: 45,
			Steps: []nativeImageJobStep{
				{Name: "Build image (and push on main)", Uses: "docker/build-push-action@v7", With: map[string]string{"cache-from": "type=gha,scope=image-amd64"}},
				{Name: "Build shared library (extract artifacts)", Uses: "docker/build-push-action@v7", With: map[string]string{"cache-from": "type=gha,scope=image-amd64"}},
			},
		},
		"publish-manifest": {},
		"smoke": {Steps: []nativeImageJobStep{
			{Run: "docker run -d --name geyser -p 19132:19132/udp fake:" + nativeSmokeFixtureName},
		}},
	}}
	gate := func() nativeImageJob {
		return nativeImageJob{Needs: "build", If: "github.event_name != 'pull_request'"}
	}
	for _, name := range nativeIntegrationGates {
		baseline.Jobs[name] = gate()
	}
	if err := validateNativeImageWorkflow(baseline); err != nil {
		t.Fatalf("baseline should pass: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*nativeImageWorkflow)
	}{
		{"thirty minute cap returns", func(w *nativeImageWorkflow) {
			job := w.Jobs["build"]
			job.TimeoutMinutes = 30
			w.Jobs["build"] = job
		}},
		{"no timeout at all", func(w *nativeImageWorkflow) {
			job := w.Jobs["build"]
			job.TimeoutMinutes = 360
			w.Jobs["build"] = job
		}},
		{"shared build loses the image cache", func(w *nativeImageWorkflow) {
			job := w.Jobs["build"]
			job.Steps[1].With["cache-from"] = "type=gha,scope=shared-amd64"
			w.Jobs["build"] = job
		}},
		{"integration gate skipped on main", func(w *nativeImageWorkflow) {
			w.Jobs["go-integration"] = nativeImageJob{Needs: "build", If: "github.event_name == 'pull_request'"}
		}},
		{"integration gate no longer waits for the build", func(w *nativeImageWorkflow) {
			w.Jobs["rust-subprocess-integration"] = nativeImageJob{If: "github.event_name != 'pull_request'"}
		}},
		{"runtime gate deleted", func(w *nativeImageWorkflow) {
			delete(w.Jobs, "rust-integration")
		}},
		{"smoke uses the default config", func(w *nativeImageWorkflow) {
			w.Jobs["smoke"] = nativeImageJob{Steps: []nativeImageJobStep{{Run: "docker run -d --name geyser fake:tag"}}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			workflow := nativeImageWorkflow{Jobs: map[string]nativeImageJob{}}
			for name, job := range baseline.Jobs {
				workflow.Jobs[name] = job
			}
			build := workflow.Jobs["build"]
			build.Steps = append([]nativeImageJobStep(nil), build.Steps...)
			for i := range build.Steps {
				with := map[string]string{}
				for key, value := range build.Steps[i].With {
					with[key] = value
				}
				build.Steps[i].With = with
			}
			workflow.Jobs["build"] = build
			tt.mutate(&workflow)
			if err := validateNativeImageWorkflow(workflow); err == nil {
				t.Fatal("mutation unexpectedly satisfied the native image workflow contract")
			}
		})
	}
}

func TestNativeSmokeFixtureRejectsMutations(t *testing.T) {
	t.Parallel()

	baseline := "bedrock:\n  address: 0.0.0.0\n  port: 19132\n  transport: both\n"
	if err := validateNativeSmokeFixtureFile(baseline); err != nil {
		t.Fatalf("baseline should pass: %v", err)
	}
	for name, mutated := range map[string]string{
		"nethernet only": "bedrock:\n  address: 0.0.0.0\n  port: 19132\n  transport: nethernet\n",
		"loopback bind":  "bedrock:\n  address: 127.0.0.1\n  port: 19132\n  transport: both\n",
		"other port":     "bedrock:\n  address: 0.0.0.0\n  port: 19133\n  transport: both\n",
	} {
		mutated := mutated
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := validateNativeSmokeFixtureFile(mutated); err == nil {
				t.Fatal("mutation unexpectedly satisfied the smoke fixture contract")
			}
		})
	}
}
