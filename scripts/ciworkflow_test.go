package scripts

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestMain(m *testing.M) {
	// Workflow and script fixtures are addressed from the repository root.
	if err := os.Chdir(".."); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	closeSharedUpdateServer()
	os.Exit(code)
}

type workflow struct {
	On          map[string]any `yaml:"on"`
	Permissions map[string]string
	Jobs        map[string]struct {
		If          string
		Uses        string
		With        map[string]any
		Needs       needs
		Environment string
		Permissions map[string]string
		Strategy    struct {
			Matrix struct {
				Include []map[string]string
			}
		}
		Steps []struct {
			Uses string
			Run  string
			With map[string]any
		}
	}
}

// needs accepts both forms of a job's needs: a single job or a list.
type needs []string

func (n *needs) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		*n = needs{node.Value}
		return nil
	}
	return node.Decode((*[]string)(n))
}

func loadWorkflow(t *testing.T, name string) workflow {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(".github", "workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secrets.") {
		t.Errorf("%s must not reference secrets", name)
	}
	var wf workflow
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return wf
}

func TestWorkflowsHardening(t *testing.T) {
	pinned := regexp.MustCompile(`^[^@\s]+@[0-9a-f]{40}$`)
	for _, name := range []string{"ci.yml", "release.yml"} {
		wf := loadWorkflow(t, name)
		for _, trigger := range []string{"pull_request_target", "workflow_run"} {
			if _, ok := wf.On[trigger]; ok {
				t.Errorf("%s must not use %s", name, trigger)
			}
		}
		if len(wf.Permissions) != 1 || wf.Permissions["contents"] != "read" {
			t.Errorf("%s permissions = %v, want only contents: read", name, wf.Permissions)
		}
		for jobName, job := range wf.Jobs {
			for _, step := range job.Steps {
				if strings.Contains(step.Run, "${{") {
					t.Errorf("%s/%s: pass expressions through env, not inline in run: %q", name, jobName, step.Run)
				}
				if step.Uses == "" {
					continue
				}
				if !pinned.MatchString(step.Uses) {
					t.Errorf("%s/%s uses %q, want a full commit SHA pin", name, jobName, step.Uses)
				}
				if strings.HasPrefix(step.Uses, "actions/checkout@") && step.With["persist-credentials"] != false {
					t.Errorf("%s/%s checkout must set persist-credentials: false", name, jobName)
				}
			}
		}
	}
}

func TestCIWorkflowIsUnprivileged(t *testing.T) {
	wf := loadWorkflow(t, "ci.yml")
	for _, trigger := range []string{"pull_request", "workflow_call"} {
		if _, ok := wf.On[trigger]; !ok {
			t.Errorf("ci.yml must run on %s", trigger)
		}
	}
	for name, job := range wf.Jobs {
		if job.Permissions != nil {
			t.Errorf("ci.yml job %s must not override permissions", name)
		}
	}
}

// The CI job is the check required to merge: it must run even when other
// jobs fail, and depend on every one of them.
func TestCIWorkflowGate(t *testing.T) {
	wf := loadWorkflow(t, "ci.yml")
	gate, ok := wf.Jobs["ci"]
	if !ok {
		t.Fatal("ci.yml must have a ci job aggregating the other jobs")
	}
	if gate.If != "always()" {
		t.Errorf("ci job if = %q, want always() so that failures are reported", gate.If)
	}
	for name := range wf.Jobs {
		if name != "ci" && !slices.Contains(gate.Needs, name) {
			t.Errorf("ci job must need %s", name)
		}
	}
}

// releasePlatforms returns the os/arch targets of scripts/platforms.sh.
func releasePlatforms(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile("scripts/platforms.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^PLATFORMS=\((.*)\)\r?$`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("no PLATFORMS in scripts/platforms.sh")
	}
	return strings.Fields(string(m[1]))
}

// The package job needs a prefix for every release platform, built on a
// runner of its OS.
func TestCIBuildsReleasePlatforms(t *testing.T) {
	var targets []string
	for _, entry := range loadWorkflow(t, "ci.yml").Jobs["build"].Strategy.Matrix.Include {
		for _, target := range strings.Fields(entry["targets"]) {
			if !strings.HasPrefix(target, entry["goos"]+"/") {
				t.Errorf("%s runner builds %s", entry["goos"], target)
			}
			targets = append(targets, target)
		}
	}
	slices.Sort(targets)
	if want := slices.Sorted(slices.Values(releasePlatforms(t))); !slices.Equal(targets, want) {
		t.Errorf("CI builds %v, want %v", targets, want)
	}
}

func TestReleaseWorkflowGating(t *testing.T) {
	wf := loadWorkflow(t, "release.yml")
	if len(wf.On) != 1 || wf.On["workflow_dispatch"] == nil {
		t.Errorf("release.yml must only run on workflow_dispatch, got %v", wf.On)
	}
	if wf.Jobs["check"].If != "github.ref == 'refs/heads/main'" {
		t.Errorf("check job if = %q, must only release main", wf.Jobs["check"].If)
	}
	// Tag validation and superseded-promotion protection need every tag.
	for _, name := range []string{"check", "publish"} {
		fullClone := false
		for _, step := range wf.Jobs[name].Steps {
			if strings.HasPrefix(step.Uses, "actions/checkout@") && step.With["fetch-depth"] == 0 {
				fullClone = true
			}
		}
		if !fullClone {
			t.Errorf("%s must check out full history and tags (fetch-depth: 0)", name)
		}
	}
	if wf.Jobs["ci"].Uses != "./.github/workflows/ci.yml" {
		t.Errorf("release ci job uses %q, want ./.github/workflows/ci.yml", wf.Jobs["ci"].Uses)
	}
	if tag := wf.Jobs["ci"].With["tag"]; tag != "${{ inputs.tag }}" {
		t.Errorf("release ci job builds tag %v, want ${{ inputs.tag }}", tag)
	}
	for job, needs := range map[string][]string{"ci": {"check"}, "publish": {"ci"}, "homebrew": {"publish"}} {
		for _, need := range needs {
			if !slices.Contains(wf.Jobs[job].Needs, need) {
				t.Errorf("%s must need %s, got %v", job, need, wf.Jobs[job].Needs)
			}
		}
	}
	// The GITHUB_TOKEN never gets write access to the repository: the
	// release, its tag, and the tap pull request use dd-octo-sts tokens.
	wantPermissions := map[string]map[string]string{
		"publish":  {"contents": "read", "id-token": "write", "attestations": "write"},
		"homebrew": {"contents": "read", "id-token": "write", "attestations": "read"},
	}
	for name, job := range wf.Jobs {
		want, ok := wantPermissions[name]
		if !ok {
			if job.Permissions != nil {
				t.Errorf("only the publish and homebrew jobs may set permissions; %s sets %v", name, job.Permissions)
			}
			continue
		}
		if !maps.Equal(job.Permissions, want) {
			t.Errorf("%s permissions = %v, want %v", name, job.Permissions, want)
		}
	}
	for name := range wantPermissions {
		if _, ok := wf.Jobs[name]; !ok {
			t.Errorf("release.yml has no %s job", name)
		}
	}

	environment := wf.Jobs["publish"].Environment
	if environment == "" {
		t.Fatal("publish must use an environment identity distinct from Homebrew")
	}
	if wf.Jobs["homebrew"].Environment != "" {
		t.Error("homebrew must keep the branch identity required by the tap's STS policy")
	}
	raw, err := os.ReadFile(".github/chainguard/self.release.sts.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var policy struct {
		Subject string
	}
	if err := yaml.Unmarshal(raw, &policy); err != nil {
		t.Fatal(err)
	}
	wantSubject := "repo:datadog-labs@259158689/bits-cli@1405976060:environment:" + environment
	if policy.Subject != wantSubject {
		t.Errorf("release policy subject = %q, want publish job identity %q", policy.Subject, wantSubject)
	}
}

// command prepares name to run in dir with an environment isolated from the
// caller's: no inherited git, dist, or build settings, and a gh stub that
// fails, so that a test can never reach GitHub.
func command(t *testing.T, dir, name string, args ...string) *exec.Cmd {
	t.Helper()
	bin := t.TempDir()
	stub := "#!/bin/sh\necho 'gh is stubbed in tests' >&2\nexit 99\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	for _, kv := range os.Environ() {
		key, value, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(key, "GIT_"), slices.Contains([]string{"BUILD_DIR", "BUILD_LIBEXEC", "DIST_DIR", "GOARCH", "GOOS", "VERSION"}, key):
			continue
		case key == "PATH":
			kv = "PATH=" + bin + string(os.PathListSeparator) + value
		}
		cmd.Env = append(cmd.Env, kv)
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TEMPLATE_DIR=")
	return cmd
}

// publish.sh publishes a draft only if it holds the assets the job built.
func TestPublishChecksDraftAssets(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("publish.sh runs on Linux and requires GNU sha256sum")
	}
	script, err := os.ReadFile("scripts/publish.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		tamper      string
		existing    bool
		mutable     bool
		wrongCommit bool
		tagExists   bool
		superseded  bool
		retry       string
		wantLog     string
		wantFail    bool
	}{
		{name: "matching draft", wantLog: "create\npublish\nlatest\n"},
		{name: "edited draft", tamper: "draft", wantLog: "create\n", wantFail: true},
		{name: "partial asset lookup failure", tamper: "partial", wantLog: "create\n", wantFail: true},
		{name: "swapped as it is published", tamper: "published", wantLog: "create\npublish\n", wantFail: true},
		{name: "resume verified release", existing: true, wantLog: "latest\n"},
		{name: "reject mutable release", existing: true, mutable: true, wantFail: true},
		{name: "reject another commit", existing: true, wrongCommit: true, wantFail: true},
		{name: "reject different published assets", existing: true, tamper: "published", wantFail: true},
		{name: "reject existing tag without a release", tagExists: true, wantFail: true},
		{name: "do not roll back a newer release", existing: true, superseded: true, wantFail: true},
		{name: "retry promotion failure", retry: "latest", wantLog: "create\npublish\nlatest\nlatest\n"},
		{name: "retry post-publish lookup failure", retry: "lookup", wantLog: "create\npublish\nlatest\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, dist, bin := t.TempDir(), t.TempDir(), t.TempDir()
			for _, args := range [][]string{{"init", "-q", repo}, {"-C", repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "--allow-empty", "-qm", "fixture"}} {
				if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
					t.Fatalf("git: %v\n%s", err, out)
				}
			}
			head, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
			if err != nil {
				t.Fatal(err)
			}
			target := strings.TrimSpace(string(head))
			if tc.wrongCommit {
				target = strings.Repeat("0", 40)
			}
			if tc.superseded || tc.tagExists {
				tag := "v1.2.3"
				if tc.superseded {
					tag = "v1.2.4"
				}
				if out, err := exec.Command("git", "-C", repo, "tag", tag).CombinedOutput(); err != nil {
					t.Fatalf("git tag: %v\n%s", err, out)
				}
			}
			scripts := filepath.Join(repo, "scripts")
			if err := os.Mkdir(scripts, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(scripts, "publish.sh")
			if err := os.WriteFile(path, script, 0o755); err != nil {
				t.Fatal(err)
			}
			archive := "bits_1.2.3_linux_amd64.tar.gz"
			if err := os.WriteFile(filepath.Join(dist, archive), []byte("built"), 0o644); err != nil {
				t.Fatal(err)
			}
			sum := func(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
			checksums := sum([]byte("built")) + "  " + archive + "\n"
			if err := os.WriteFile(filepath.Join(dist, "bits_1.2.3_checksums.txt"), []byte(checksums), 0o644); err != nil {
				t.Fatal(err)
			}
			listing := func(content string) []byte {
				return []byte(sum([]byte(content)) + "  " + archive + "\n" + sum([]byte(checksums)) + "  bits_1.2.3_checksums.txt\n")
			}
			draft, published := "built", "built"
			switch tc.tamper {
			case "draft":
				draft, published = "swapped", "swapped"
			case "published":
				published = "swapped"
			}
			for name, content := range map[string][]byte{"draft": listing(draft), "published": listing(published), "log": nil} {
				if err := os.WriteFile(filepath.Join(bin, name), content, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.existing {
				if err := os.WriteFile(filepath.Join(bin, "exists"), []byte("false\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.retry != "" {
				if err := os.WriteFile(filepath.Join(bin, "fail-"+tc.retry), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			immutable := "true"
			if tc.mutable {
				immutable = "false"
			}
			gh := `#!/bin/sh
case "$1 $2 $*" in
"release view "*isDraft*) cat "$BITS_TEST_GH/exists" 2>/dev/null ;;
"release view "*isImmutable*) if [ -f "$BITS_TEST_GH/fail-lookup" ]; then rm "$BITS_TEST_GH/fail-lookup"; exit 1; fi; echo ` + immutable + ` ;;
"release view "*) if [ -f "$BITS_TEST_GH/exists" ] && [ "$(cat "$BITS_TEST_GH/exists")" = false ]; then cat "$BITS_TEST_GH/published"; else cat "$BITS_TEST_GH/draft"; fi; [ "$BITS_TEST_TAMPER" != partial ] ;;
"release create "*) echo create >>"$BITS_TEST_GH/log"; echo true >"$BITS_TEST_GH/exists" ;;
"release edit "*--draft=false*)
    [ "$4" = --target ] && [ "$5" = ` + target + ` ] && [ "$7" = --prerelease=false ] && [ "$8" = --latest=false ] || exit 1
    echo publish >>"$BITS_TEST_GH/log"
    echo false >"$BITS_TEST_GH/exists"
    ;;
"release edit "*--latest*) [ "$4" = --prerelease=false ] || exit 1; echo latest >>"$BITS_TEST_GH/log"; if [ -f "$BITS_TEST_GH/fail-latest" ]; then rm "$BITS_TEST_GH/fail-latest"; exit 1; fi ;;
"api "*) echo ` + target + ` ;;
*) exit 99 ;;
esac
`
			if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
				t.Fatal(err)
			}
			attempts := 1
			if tc.retry != "" {
				attempts = 2
			}
			for attempt := range attempts {
				cmd := command(t, "", "bash", path, "v1.2.3")
				cmd.Env = append(cmd.Env, "DIST_DIR="+dist, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "BITS_TEST_GH="+bin, "BITS_TEST_TAMPER="+tc.tamper)
				out, err := cmd.CombinedOutput()
				wantFail := tc.wantFail || tc.retry != "" && attempt == 0
				if (err != nil) != wantFail {
					t.Fatalf("attempt %d = %v, want failure %v:\n%s", attempt, err, wantFail, out)
				}
			}
			calls, err := os.ReadFile(filepath.Join(bin, "log"))
			if err != nil || string(calls) != tc.wantLog {
				t.Fatalf("calls=%q, %v; want %q", calls, err, tc.wantLog)
			}
		})
	}
}

func TestReleaseCheck(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a Unix file URL and shell paths")
	}
	dir := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := command(t, dir, "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	check := func(t *testing.T, dir, tag string) error {
		t.Helper()
		return command(t, dir, "bash", "scripts/release.sh", "--check", tag).Run()
	}
	data, err := os.ReadFile("scripts/release.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "release.sh"), data, 0o755); err != nil {
		t.Fatal(err)
	}
	git(dir, "init", "-q")
	git(dir, "add", "scripts")
	git(dir, "commit", "-q", "-m", "init")

	if err := check(t, dir, "v3.1.4"); err != nil {
		t.Errorf("first release must accept any tag: %v", err)
	}
	git(dir, "tag", "v0.9.0")
	git(dir, "tag", "v0.10.0")
	git(dir, "tag", "v1.0.0-rc.1")
	for tag, ok := range map[string]bool{
		"v0.10.1": true, "v0.11.0": true, "v1.0.0": true,
		"v0.10.0": false, "v0.9.1": false, "v0.10.2": false, "v0.12.0": false, "v2.0.0": false,
	} {
		t.Run(tag, func(t *testing.T) {
			t.Parallel()
			if err := check(t, dir, tag); (err == nil) != ok {
				t.Errorf("release.sh --check %s: err = %v, want ok = %v", tag, err, ok)
			}
		})
	}

	// A shallow clone has no tags; the check must fail instead of treating
	// the tag as a first release.
	shallow := filepath.Join(t.TempDir(), "shallow")
	git("", "clone", "-q", "--depth", "1", "--no-tags", "file://"+dir, shallow)
	if err := check(t, shallow, "v3.1.4"); err == nil {
		t.Error("release.sh --check must fail in a shallow clone")
	}
}

// Each release script validates its tag before having any side effect.
func TestScriptsRejectInvalidTags(t *testing.T) {
	t.Parallel()
	invalidTags := []string{"", "main", "v1.2", "1.2.3", "v01.2.3", "v1.2.3-rc1", "refs/tags/v1.2.3"}
	for _, args := range [][]string{{"bash", "scripts/dist.sh"}, {"bash", "scripts/dist.sh", "--sbom"}, {"bash", "scripts/package.sh"}, {"bash", "scripts/package.sh", "--sbom"}, {"bash", "scripts/publish.sh"}, {"bash", "scripts/release.sh"}, {"bash", "scripts/release.sh", "--check"}} {
		if _, err := exec.LookPath(args[0]); err != nil {
			t.Logf("skipping %s: %v", args[0], err)
			continue
		}
		script := strings.Join(args, " ")
		t.Run(script, func(t *testing.T) {
			t.Parallel()
			for _, tag := range invalidTags {
				t.Run(tag, func(t *testing.T) {
					t.Parallel()
					out, err := command(t, "", args[0], append(args[1:], tag)...).CombinedOutput()
					if err == nil || !strings.Contains(string(out), "usage:") {
						t.Errorf("%s %q: want usage error, got %v: %s", script, tag, err, out)
					}
				})
			}
		})
	}
	t.Run("ruby scripts/homebrew.rb", func(t *testing.T) {
		t.Parallel()
		if _, err := exec.LookPath("ruby"); err != nil {
			t.Skip("ruby is required to test scripts/homebrew.rb")
		}
		var cases [][]string
		for _, prefix := range [][]string{nil, {"--dry-run"}} {
			for _, tag := range invalidTags {
				cases = append(cases, append(slices.Clone(prefix), tag))
			}
		}
		input, err := json.Marshal(cases)
		if err != nil {
			t.Fatal(err)
		}
		cmd := command(t, "", "ruby", "-r", "./scripts/homebrew.rb", "-e", `
			results = JSON.parse(STDIN.read).map do |argv|
				begin
					main(argv.dup)
					{ ok: true, msg: "" }
				rescue SystemExit => e
					{ ok: e.success?, msg: e.message }
				end
			end
			STDOUT.write(JSON.generate(results))
		`)
		cmd.Stdin = bytes.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("ruby homebrew.rb invalid tags: %v", err)
		}
		var results []struct {
			OK  bool   `json:"ok"`
			Msg string `json:"msg"`
		}
		if err := json.Unmarshal(out, &results); err != nil {
			t.Fatalf("decode ruby results: %v\n%s", err, out)
		}
		for i, res := range results {
			if res.OK || !strings.Contains(res.Msg, "usage:") {
				t.Errorf("homebrew.rb %q: want usage error, got ok=%v msg=%q", cases[i], res.OK, res.Msg)
			}
		}
	})
}

// Render the formula for every released platform and reject missing values.
func TestHomebrewTemplate(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ruby"); err != nil {
		t.Skip("ruby is required to render Homebrew templates")
	}
	var platforms []string
	for _, platform := range releasePlatforms(t) {
		if !strings.HasPrefix(platform, "windows/") {
			platforms = append(platforms, strings.ReplaceAll(platform, "/", "_"))
		}
	}
	args := []string{"-r", "./scripts/homebrew.rb", "-e", `print render("bits.rb", ARGV.map { |arg| arg.split("=", 2) }.to_h)`, "--", "version=1.2.3"}
	checksums := make(map[string]string)
	for i, platform := range platforms {
		checksums[platform] = strings.Repeat(string(rune('a'+i)), 64)
		args = append(args, "sha256_"+platform+"="+checksums[platform])
	}
	formula, err := command(t, "", "ruby", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("render formula: %v\n%s", err, formula)
	}
	formulaText := strings.ReplaceAll(string(formula), "\r\n", "\n")
	if strings.Contains(formulaText, "\n  version ") {
		t.Fatal("formula should let Homebrew infer the version from its release URLs")
	}
	for _, platform := range platforms {
		url := `url "https://github.com/datadog-labs/bits-cli/releases/download/v1.2.3/bits_1.2.3_` + platform + `.tar.gz"`
		sha := `sha256 "` + checksums[platform] + `"`
		if !strings.Contains(formulaText, url+"\n      "+sha) {
			t.Errorf("formula must install %s with %s and %s", platform, url, sha)
		}
	}
	if got, want := strings.Count(formulaText, "url \""), len(platforms); got != want {
		t.Errorf("formula template has %d URLs, want one per released platform (%d)", got, want)
	}
	if out, err := command(t, "", "ruby", args[:len(args)-1]...).CombinedOutput(); err == nil || !strings.Contains(string(out), "key not found") {
		t.Fatalf("missing checksum should fail rendering: %v\n%s", err, out)
	}
}

func TestHomebrewChecksums(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ruby"); err != nil {
		t.Skip("ruby is required to verify Homebrew checksums")
	}
	archive := filepath.Join(t.TempDir(), "archive.tar.gz")
	if err := os.WriteFile(archive, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	const checksum = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	entry := checksum + "  archive.tar.gz\n"
	cases := []struct {
		name, manifest, want string
	}{
		{"valid", entry, checksum},
		{"missing", "", "expected exactly one SHA-256"},
		{"duplicate", entry + entry, "expected exactly one SHA-256"},
		{"malformed", "invalid  archive.tar.gz\n", "expected exactly one SHA-256"},
		{"mismatch", strings.Repeat("0", 64) + "  archive.tar.gz\n", "checksum mismatch"},
	}
	manifests := make([]string, len(cases))
	for i, tc := range cases {
		manifests[i] = tc.manifest
	}
	input, err := json.Marshal(manifests)
	if err != nil {
		t.Fatal(err)
	}
	cmd := command(t, "", "ruby", "-r", "./scripts/homebrew.rb", "-e", `
		results = JSON.parse(STDIN.read).map do |manifest|
			begin
				{ ok: true, out: verified_checksum(ARGV[0], manifest) }
			rescue SystemExit => e
				{ ok: e.success?, out: e.message }
			end
		end
		STDOUT.write(JSON.generate(results))
	`, "--", archive)
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ruby verified_checksum: %v", err)
	}
	var results []struct {
		OK  bool   `json:"ok"`
		Out string `json:"out"`
	}
	if err := json.Unmarshal(out, &results); err != nil {
		t.Fatalf("decode ruby results: %v\n%s", err, out)
	}
	for i, tc := range cases {
		res := results[i]
		if res.OK != (tc.name == "valid") || !strings.Contains(res.Out, tc.want) {
			t.Errorf("%s: got ok=%v out=%q; want %q", tc.name, res.OK, res.Out, tc.want)
		}
	}
}

// TestDistArchives runs dist.sh, and so package.sh, against a stub build.sh
// and checks the published install prefix layout, with and without SBOMs, including checksums for every asset.
func TestDistArchives(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses Unix shell paths and executable stubs")
	}
	t.Run("archives", func(t *testing.T) { t.Parallel(); testDistArchives(t, false, "") })
	t.Run("sbom in relative DIST_DIR", func(t *testing.T) { t.Parallel(); testDistArchives(t, true, "out") })
}

// releaseFixture copies the release scripts into a git repository, with
// stubs for build.sh, syft, and go version -m. A stub bits executable holds
// its platform, version, revision, and modified state, as build info would.
func releaseFixture(t *testing.T, sbom bool) (dir string, run func(args ...string) *exec.Cmd) {
	t.Helper()
	dir = t.TempDir()
	for _, file := range []string{"scripts/dist.sh", "scripts/package.sh", "scripts/platforms.sh", "README.md", "LICENSE", "LICENSE-3rdparty.csv"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stubs := map[string]string{
		"build.sh": `#!/usr/bin/env bash
set -eu
for target in "$@"; do
    prefix="$BUILD_DIR/${target/\//-}"
    mkdir -p "$prefix/bin"
    out="$prefix/bin/bits"
    [[ $target == windows/* ]] && out=$out.exe
    echo "$target $VERSION $(git rev-parse HEAD) false" >"$out"
    chmod +x "$out"
    if [[ $target == darwin/* ]]; then
        mkdir -p "$prefix/libexec/bits/tool"
        echo tool >"$prefix/libexec/bits/tool/tool"
    fi
    echo "$prefix"
done
`,
		"go": `#!/usr/bin/env bash
set -eu
[[ "$1 $2" == "version -m" ]] || exit 99
read -r platform version revision modified <"$3"
printf '%s: go\n\tbuild\tGOARCH=%s\n\tbuild\tGOOS=%s\n\tbuild\tvcs.revision=%s\n\tbuild\tvcs.modified=%s\n' \
    "$3" "${platform#*/}" "${platform%/*}" "$revision" "$modified"
`,
		// Check the scan input and format, then stand in for Syft's output.
		"syft": `#!/usr/bin/env bash
set -euo pipefail
[[ $# == 3 && "$2" == --output && "$3" == spdx-json=* ]]
if [[ "$1" == *.zip ]]; then unzip -t "$1" >/dev/null; else tar -tzf "$1" >/dev/null; fi
printf '%s\n' "$1" >"${3#spdx-json=}"
`,
	}
	if !sbom {
		stubs["syft"] = "#!/usr/bin/env bash\nexit 99\n"
	}
	stubDir := filepath.Join(dir, "stubs")
	if err := os.Mkdir(stubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range stubs {
		path := filepath.Join(stubDir, name)
		if name == "build.sh" {
			path = filepath.Join(dir, "scripts", name)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "init"}} {
		cmd := command(t, dir, "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run = func(args ...string) *exec.Cmd {
		cmd := command(t, dir, "bash", args...)
		for i, kv := range cmd.Env {
			if strings.HasPrefix(kv, "PATH=") {
				cmd.Env[i] = "PATH=" + stubDir + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
			}
		}
		return cmd
	}
	return dir, run
}

func TestPackageRejectsBuilds(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("package.sh runs on Unix")
	}
	dir, run := releaseFixture(t, false)
	revision := strings.Repeat("0", 40)
	for _, tc := range []struct {
		name, prefix, bits, want string
	}{
		{"missing", "darwin-amd64", "", "no darwin/amd64 prefix"},
		{"other commit", "linux-amd64", "linux/amd64 1.2.3 " + revision + " false", "not a clean linux/amd64 build"},
		{"modified", "linux-amd64", "linux/amd64 1.2.3 HEAD true", "not a clean linux/amd64 build"},
		{"other platform", "linux-amd64", "linux/arm64 1.2.3 HEAD false", "not a clean linux/amd64 build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			build, dist := t.TempDir(), t.TempDir()
			cmd := run(append([]string{"scripts/build.sh"}, releasePlatforms(t)...)...)
			cmd.Env = append(cmd.Env, "BUILD_DIR="+build, "VERSION=1.2.3")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("build.sh: %v\n%s", err, out)
			}
			prefix := filepath.Join(build, tc.prefix)
			if tc.bits == "" {
				if err := os.RemoveAll(prefix); err != nil {
					t.Fatal(err)
				}
			} else {
				head, err := command(t, dir, "git", "rev-parse", "HEAD").Output()
				if err != nil {
					t.Fatal(err)
				}
				bits := strings.Replace(tc.bits, "HEAD", strings.TrimSpace(string(head)), 1)
				if err := os.WriteFile(filepath.Join(prefix, "bin", "bits"), []byte(bits+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd = run("scripts/package.sh", "v1.2.3")
			cmd.Env = append(cmd.Env, "BUILD_DIR="+build, "DIST_DIR="+dist)
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), tc.want) {
				t.Errorf("package.sh: %v\n%s\nwant %q", err, out, tc.want)
			}
			if entries, _ := os.ReadDir(dist); len(entries) != 0 {
				t.Errorf("package.sh wrote %v", entries)
			}
		})
	}
}

func testDistArchives(t *testing.T, sbom bool, distDir string) {
	t.Helper()
	dir, run := releaseFixture(t, sbom)
	args := []string{"scripts/dist.sh"}
	if sbom {
		args = append(args, "--sbom")
	}
	cmd := run(append(args, "v1.2.3")...)
	if distDir != "" {
		cmd.Env = append(cmd.Env, "DIST_DIR="+distDir)
	} else {
		distDir = "dist"
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dist.sh: %v\n%s", err, out)
	}

	dist := filepath.Join(dir, distDir)
	entries, err := os.ReadDir(dist)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	want := []string{
		"bits_1.2.3_checksums.txt",
		"bits_1.2.3_darwin_amd64.tar.gz",
		"bits_1.2.3_darwin_arm64.tar.gz",
		"bits_1.2.3_linux_amd64.tar.gz",
		"bits_1.2.3_linux_arm64.tar.gz",
		"bits_1.2.3_windows_amd64.zip",
		"bits_1.2.3_windows_arm64.zip",
	}
	if sbom {
		for _, archive := range want[1:] {
			want = append(want, archive+".sbom.json")
		}
		slices.Sort(want)
	}
	if !slices.Equal(names, want) {
		t.Fatalf("dist contents = %v, want %v", names, want)
	}
	manifest, err := os.ReadFile(filepath.Join(dist, "bits_1.2.3_checksums.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range want[1:] {
		if !strings.Contains(string(manifest), "  "+name+"\n") {
			t.Errorf("checksums missing %s", name)
		}
	}

	check := exec.Command("sha256sum", "--check", "bits_1.2.3_checksums.txt")
	if _, err := exec.LookPath("sha256sum"); err != nil {
		check = exec.Command("shasum", "-a", "256", "--check", "bits_1.2.3_checksums.txt")
	}
	check.Dir = dist
	if out, err := check.CombinedOutput(); err != nil {
		t.Errorf("checksums do not verify: %v\n%s", err, out)
	}

	for _, platform := range []string{"darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64", "windows/amd64", "windows/arm64"} {
		windows := strings.HasPrefix(platform, "windows/")
		extension, executable := ".tar.gz", "bits"
		if windows {
			extension, executable = ".zip", "bits.exe"
		}
		archive := filepath.Join(dist, "bits_1.2.3_"+strings.ReplaceAll(platform, "/", "_")+extension)
		var files map[string]tarFile
		if windows {
			files = readZip(t, archive)
		} else {
			files = readTarGz(t, archive)
		}
		want := []string{"bin/" + executable, "share/doc/bits/LICENSE", "share/doc/bits/LICENSE-3rdparty.csv", "share/doc/bits/README.md"}
		if strings.HasPrefix(platform, "darwin/") {
			want = append(want, "libexec/bits/tool/tool")
		}
		slices.Sort(want)
		if got := slices.Sorted(maps.Keys(files)); !slices.Equal(got, want) {
			t.Errorf("%s contains %v, want %v", archive, got, want)
		}
		bits := files["bin/"+executable]
		if bits.mode&0o111 == 0 || !strings.HasPrefix(bits.body, platform+" 1.2.3 ") {
			t.Errorf("%s: bits mode %o body %q", archive, bits.mode, bits.body)
		}
	}
}

func readZip(t *testing.T, path string) map[string]tarFile {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zr.Close() }()
	files := make(map[string]tarFile)
	for _, file := range zr.File {
		if file.FileInfo().IsDir() {
			continue
		}
		if !file.Mode().IsRegular() {
			t.Fatalf("%s: %s is neither a file nor a directory, which bits update cannot unpack", path, file.Name)
		}
		r, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
		files[file.Name] = tarFile{mode: int64(file.Mode().Perm()), body: string(body)}
	}
	return files
}

type tarFile struct {
	mode int64
	body string
}

func readTarGz(t *testing.T, path string) map[string]tarFile {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]tarFile{}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			t.Fatalf("%s: %s is neither a file nor a directory, which bits update cannot unpack", path, hdr.Name)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[hdr.Name] = tarFile{mode: hdr.Mode, body: string(body)}
	}
}
