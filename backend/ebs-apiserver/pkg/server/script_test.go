package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/registry/rest"

	ebsv1 "ebs-api/ebs/v1"
	"ebs-apiserver/pkg/storage/es"
)

func TestDefaultRpmbuildSourcePlan(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, _ := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	script = strings.ReplaceAll(script, "time.sleep(2)", "time.sleep(0)")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "http_proxy=", "https_proxy=", "all_proxy=", "NO_PROXY=127.0.0.1",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	root := t.TempDir()
	origin := filepath.Join(root, "repo.git")
	git("init", "--initial-branch=main", origin)
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(origin, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func() string {
		git("-C", origin, "add", "-A")
		git("-C", origin, "commit", "-m", "fixture")
		return git("-C", origin, "rev-parse", "HEAD")
	}
	write("example.spec", "Name: example\n")
	write("src/code", "fixed source\n")
	write("src/omit/file", "excluded\n")
	if err := os.Symlink("code", filepath.Join(origin, "src", "link")); err != nil {
		t.Fatal(err)
	}
	fixed := commit()
	write("src/code", "changed branch\n")
	newer := commit()
	if err := os.Symlink("/etc/passwd", filepath.Join(origin, "unsafe")); err != nil {
		t.Fatal(err)
	}
	unsafe := commit()
	git("-C", origin, "rm", "unsafe")
	write("pointer", "version https://git-lfs.github.com/spec/v1\noid sha256:"+strings.Repeat("a", 64)+"\nsize 1\n")
	write(".lfsconfig", "[lfs]\nurl = https://lfs.example/objects\nfetchinclude = omitted\n")
	lfs := commit()
	git("-C", origin, "rm", "pointer", ".lfsconfig")
	git("-C", origin, "update-index", "--add", "--cacheinfo", "160000,"+fixed+",module")
	git("-C", origin, "commit", "-m", "gitlink")
	gitlink := git("-C", origin, "rev-parse", "HEAD")
	git("-C", origin, "tag", "-a", "pinned", "-m", "fixture", fixed)
	tagObject := git("-C", origin, "rev-parse", "refs/tags/pinned")
	server := httptest.NewServer(&cgi.Handler{
		Path: filepath.Join(git("--exec-path"), "git-http-backend"),
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	})
	defer server.Close()
	url := server.URL + "/repo.git"
	makePayload := func() map[string]any {
		return map[string]any{
			"spec_file_name": "example.spec",
			"source_plan": map[string]any{"version": 1, "manifest_present": true,
				"sources": []map[string]any{
					{"name": "main", "clone_url": url, "origin_url": url, "commit_id": fixed},
					{"name": "extra", "clone_url": url, "origin_url": url, "commit_id": newer},
				},
				"exports": []map[string]any{},
			},
		}
	}
	run := func(t *testing.T, dir string, payload map[string]any, tail string) ([]byte, error) {
		t.Helper()
		data, _ := json.Marshal(payload)
		if err := os.WriteFile(filepath.Join(dir, "payload.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, "bash")
		cmd.Env = append(env, "TEST_DIR="+dir)
		cmd.Stdin = strings.NewReader(script + `
payload=$TEST_DIR/payload.json
source_dir=$TEST_DIR/source
topdir=$TEST_DIR/rpmbuild
spec_file=example.spec
use_xz=false
prepare_source_plan
` + tail)
		return cmd.CombinedOutput()
	}
	t.Run("repository name with underscore", func(t *testing.T) {
		payload := makePayload()
		plan := payload["source_plan"].(map[string]any)
		plan["sources"].([]map[string]any)[1]["name"] = "kata_integration"
		plan["exports"] = []map[string]any{{"source": "kata_integration", "subdir": "src", "directory": "integration"}}
		dir := t.TempDir()
		out, err := run(t, dir, payload, "")
		if err != nil {
			t.Fatalf("prepare underscore source: %v\n%s", err, out)
		}
		if data, err := os.ReadFile(filepath.Join(dir, "rpmbuild/SOURCES/integration/code")); err != nil || string(data) != "changed branch\n" {
			t.Fatalf("underscore source export: %q, %v", data, err)
		}
	})
	// Naming conventions belong to API admission, not the filesystem consumer.
	for _, name := range []string{"_kata", "kata_", "Kata", "kata.integration", "kata integration", strings.Repeat("a", 64)} {
		t.Run("safe source directory "+name, func(t *testing.T) {
			payload := makePayload()
			plan := payload["source_plan"].(map[string]any)
			plan["sources"].([]map[string]any)[1]["name"] = name
			plan["exports"] = []map[string]any{{"source": name, "subdir": "src", "directory": "extra-src"}}
			dir := t.TempDir()
			out, err := run(t, dir, payload, "")
			if err != nil {
				t.Fatalf("safe directory rejected: %v\n%s", err, out)
			}
			if data, err := os.ReadFile(filepath.Join(dir, "rpmbuild/SOURCES/extra-src/code")); err != nil || string(data) != "changed branch\n" {
				t.Fatalf("source export: %q, %v", data, err)
			}
		})
	}
	for _, name := range []string{"", ".", "..", ".git", ".ebs-sources", "/kata", "../kata", "kata/integration", `kata\integration`, "kata\n", "kata\x00", "main"} {
		t.Run("unsafe source directory "+name, func(t *testing.T) {
			payload := makePayload()
			payload["source_plan"].(map[string]any)["sources"].([]map[string]any)[1]["name"] = name
			dir := t.TempDir()
			out, err := run(t, dir, payload, `touch "$TEST_DIR/build-started"`)
			if err == nil || !strings.Contains(string(out), "preparation failed") {
				t.Fatalf("unsafe name accepted: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(dir, "build-started")); !os.IsNotExist(err) {
				t.Fatalf("build started after unsafe source: %v", err)
			}
		})
	}
	t.Run("exports and fixed commits", func(t *testing.T) {
		dir := t.TempDir()
		payload := makePayload()
		plan := payload["source_plan"].(map[string]any)
		exports := []map[string]any{{"source": "extra", "subdir": "src", "directory": "extra-src", "exclude": []string{"omit"}}}
		for _, suffix := range []string{".tar", ".tar.gz", ".tar.xz", ".tar.bz2"} {
			exports = append(exports, map[string]any{"source": "main", "subdir": "src",
				"archive": map[string]any{"path": "export" + suffix, "prefix": "pkg"}, "exclude": []string{"omit"}})
		}
		plan["exports"] = exports
		var previous []byte
		for attempt := 0; attempt < 2; attempt++ {
			out, err := run(t, dir, payload, `
archive_source_directories
test ! -e "$topdir/SOURCES/extra-src.tar.gz"
test ! -e "$TEST_DIR/.ebs-sources"
python3 - "$topdir/SOURCES" <<'PY'
from pathlib import Path
import sys
import tarfile
root = Path(sys.argv[1])
assert (root / 'src/code').read_text() == 'fixed source\n'
assert (root / 'extra-src/code').read_text() == 'changed branch\n'
assert not (root / 'extra-src/omit').exists()
for suffix in ('.tar', '.tar.gz', '.tar.xz', '.tar.bz2'):
    with tarfile.open(root / ('export' + suffix)) as stream:
        assert stream.getnames() == ['pkg/code', 'pkg/link']
        assert stream.extractfile('pkg/code').read() == b'fixed source\n'
        assert stream.getmember('pkg/link').issym()
        assert all(m.mtime == 0 and m.uid == 0 and m.gid == 0 for m in stream.getmembers())
PY
`)
			if err != nil {
				t.Fatalf("prepare: %v\n%s", err, out)
			}
			for _, message := range []string{
				"Source plan: sources=2, exports=5, LFS=False",
				"Preparing source main: fetch fixed commit " + fixed,
				"Source main: fetch completed in ",
				"Source main: checkout verified, commit=" + fixed,
				"Source extra: checkout verified, commit=" + newer,
				"Source extra: ready in ",
				"Main source staging completed in ",
				`Export 1/5: source=extra, output="extra-src", started`,
				`Export 5/5: source=main, output="export.tar.bz2", completed in `,
				", bytes=",
				"Publishing prepared SPECS/SOURCES",
				"Source plan preparation completed in ",
			} {
				if !strings.Contains(string(out), message) {
					t.Fatalf("missing progress %q: %s", message, out)
				}
			}
			if strings.Contains(string(out), url) {
				t.Fatalf("progress exposed source URL: %s", out)
			}
			if _, err := os.Stat(filepath.Join(dir, "rpmbuild/SOURCES/stale")); !os.IsNotExist(err) {
				t.Fatalf("stale output survived preparation: %v", err)
			}
			archive, err := os.ReadFile(filepath.Join(dir, "rpmbuild/SOURCES/export.tar.gz"))
			if err != nil {
				t.Fatal(err)
			}
			if attempt != 0 && !bytes.Equal(previous, archive) {
				t.Fatal("archive changed when preparing identical inputs")
			}
			previous = archive
			// A rerun must replace stale outputs, not merge or reuse them.
			if err := os.WriteFile(filepath.Join(dir, "rpmbuild/SOURCES/stale"), []byte("stale"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	})
	for name, change := range map[string]func(map[string]any){
		"unknown version": func(p map[string]any) { p["version"] = 2 },
		"no main":         func(p map[string]any) { p["sources"] = p["sources"].([]map[string]any)[1:] },
		"missing commit":  func(p map[string]any) { p["sources"].([]map[string]any)[0]["commit_id"] = strings.Repeat("f", 40) },
		"unresolved URL":  func(p map[string]any) { p["sources"].([]map[string]any)[0]["clone_url"] = "git-server:///git/r" },
		"unsafe symlink":  func(p map[string]any) { p["sources"].([]map[string]any)[0]["commit_id"] = unsafe },
		"gitlink":         func(p map[string]any) { p["sources"].([]map[string]any)[0]["commit_id"] = gitlink },
		"collision":       func(p map[string]any) { p["exports"] = []map[string]any{{"source": "extra", "directory": "src"}} },
		"duplicate source": func(p map[string]any) {
			p["sources"] = append(p["sources"].([]map[string]any), p["sources"].([]map[string]any)[1])
		},
		"overlapping exports": func(p map[string]any) {
			p["exports"] = []map[string]any{{"source": "extra", "directory": "out"}, {"source": "extra", "directory": "out/nested"}}
		},
		"path escape": func(p map[string]any) {
			p["exports"] = []map[string]any{{"source": "extra", "directory": "../outside"}}
		},
		"subdir escape": func(p map[string]any) {
			p["exports"] = []map[string]any{{"source": "extra", "subdir": "../main", "directory": "out"}}
		},
		"unsupported archive": func(p map[string]any) {
			p["exports"] = []map[string]any{{"source": "extra", "archive": map[string]any{"path": "out.zip"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			payload := makePayload()
			change(payload["source_plan"].(map[string]any))
			dir := t.TempDir()
			out, err := run(t, dir, payload, `touch "$TEST_DIR/build-started"`)
			if err == nil || !strings.Contains(string(out), "preparation failed") {
				t.Fatalf("expected preparation failure: %v\n%s", err, out)
			}
			for _, path := range []string{"build-started", ".ebs-sources", "rpmbuild/SOURCES"} {
				if _, err := os.Lstat(filepath.Join(dir, path)); !os.IsNotExist(err) {
					t.Fatalf("failure left %s: %v", path, err)
				}
			}
		})
	}
	for _, commitInput := range []string{"", "--upload-pack=invalid", fixed[:12], "refs/heads/main", tagObject} {
		t.Run("reject unconfirmed commit "+commitInput, func(t *testing.T) {
			payload := makePayload()
			payload["source_plan"].(map[string]any)["sources"].([]map[string]any)[0]["commit_id"] = commitInput
			dir := t.TempDir()
			out, err := run(t, dir, payload, `touch "$TEST_DIR/build-started"`)
			if err == nil || !strings.Contains(string(out), "preparation failed") {
				t.Fatalf("unconfirmed commit accepted: %v\n%s", err, out)
			}
			if commitInput == tagObject && !strings.Contains(string(out), "checked out commit differs from plan") {
				t.Fatalf("missing checkout confirmation: %s", out)
			}
			if _, err := os.Stat(filepath.Join(dir, "build-started")); !os.IsNotExist(err) {
				t.Fatalf("build started without confirmed commit: %v", err)
			}
		})
	}
	for _, name := range []string{"../example.spec", "/example.spec", "src/code", ".git/config"} {
		t.Run("unsafe spec path "+name, func(t *testing.T) {
			payload := makePayload()
			payload["spec_file_name"] = name
			out, err := run(t, t.TempDir(), payload, "")
			if err == nil || !strings.Contains(string(out), "preparation failed") {
				t.Fatalf("unsafe spec path accepted: %v\n%s", err, out)
			}
		})
	}
	for _, present := range []bool{false, true} {
		t.Run(fmt.Sprintf("manifest present=%v", present), func(t *testing.T) {
			payload := makePayload()
			plan := payload["source_plan"].(map[string]any)
			plan["manifest_present"] = present
			plan["sources"] = plan["sources"].([]map[string]any)[:1]
			dir := t.TempDir()
			out, err := run(t, dir, payload, "archive_source_directories\n")
			if err != nil {
				t.Fatalf("prepare: %v\n%s", err, out)
			}
			_, err = os.Stat(filepath.Join(dir, "rpmbuild/SOURCES/src.tar.gz"))
			if (err == nil) == present {
				t.Fatalf("implicit archive: present=%v err=%v", present, err)
			}
		})
	}
	t.Run("LFS keeps fixed checkout and uses source origin", func(t *testing.T) {
		dir := t.TempDir()
		payload := makePayload()
		payload["use_git_lfs"] = true
		plan := payload["source_plan"].(map[string]any)
		plan["manifest_present"] = false
		plan["sources"] = plan["sources"].([]map[string]any)[:1]
		plan["sources"].([]map[string]any)[0]["origin_url"] = "https://lfs.example/source.git"
		bin := filepath.Join(dir, "bin")
		if err := os.Mkdir(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		// No external LFS storage is needed: verify the exact checkout and origin seen by git-lfs.
		stub := "#!/bin/sh\nset -eu\ntest \"$1\" = pull\n" +
			"test \"$(git rev-parse HEAD)\" = " + fixed + "\n" +
			"test \"$(git remote get-url origin)\" = https://lfs.example/source.git\n" +
			"touch \"$TEST_DIR/lfs-pulled\"\n"
		if err := os.WriteFile(filepath.Join(bin, "git-lfs"), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		// run uses the captured Git environment; add only this test's executable search path.
		originalEnv := env
		env = append(append([]string(nil), env...), "PATH="+os.Getenv("PATH"))
		defer func() { env = originalEnv }()
		out, err := run(t, dir, payload, `test -f "$TEST_DIR/lfs-pulled"`)
		if err != nil {
			t.Fatalf("LFS preparation: %v\n%s", err, out)
		}
	})
	for _, mode := range []string{"download", "failed", "pointer remains", "unavailable", "disabled", "no pointers"} {
		t.Run("manifest LFS "+mode, func(t *testing.T) {
			dir := t.TempDir()
			payload := makePayload()
			payload["use_git_lfs"] = mode != "disabled" && mode != "no pointers"
			plan := payload["source_plan"].(map[string]any)
			for _, source := range plan["sources"].([]map[string]any) {
				if mode != "no pointers" {
					source["commit_id"] = lfs
				}
				source["origin_url"] = "https://lfs.example/" + source["name"].(string) + ".git"
			}
			plan["exports"] = []map[string]any{
				{"source": "main", "archive": map[string]any{"path": "main.tar.gz", "prefix": "main"}},
				{"source": "extra", "archive": map[string]any{"path": "extra.tar.gz", "prefix": "extra"}},
			}
			bin := filepath.Join(dir, "bin")
			if err := os.Mkdir(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			stub := "#!/bin/sh\nset -eu\n" +
				"test \"$*\" = 'pull --include= --exclude= origin'\n" +
				"test \"$(git rev-parse HEAD)\" = " + lfs + "\n" +
				"test \"$(git config -f .lfsconfig lfs.url)\" = https://lfs.example/objects\n" +
				`case "$(git remote get-url origin)" in
  https://lfs.example/main.git) name=main ;;
  https://lfs.example/extra.git) name=extra ;;
  *) exit 1 ;;
esac
echo pull >> "$TEST_DIR/lfs-$name"
if [ "$(wc -l < "$TEST_DIR/lfs-$name")" -lt 10 ]; then exit 1; fi
`
			switch mode {
			case "download":
				stub += "printf 'downloaded %s content\\n' \"$name\" > pointer\n"
			case "failed":
				stub += "echo 'sensitive LFS diagnostic' >&2\nexit 1\n"
			case "unavailable", "disabled", "no pointers":
				stub = "#!/bin/sh\ntouch \"$TEST_DIR/lfs-invoked\"\nexit 127\n"
			}
			if err := os.WriteFile(filepath.Join(bin, "git-lfs"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			originalEnv := env
			env = append(append([]string(nil), env...), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			defer func() { env = originalEnv }()
			tail := `touch "$TEST_DIR/build-started"`
			if mode == "download" {
				tail += `
test "$(wc -l < "$TEST_DIR/lfs-main")" -eq 10
test "$(wc -l < "$TEST_DIR/lfs-extra")" -eq 10
python3 - "$topdir/SOURCES" <<'PY'
from pathlib import Path
import sys
import tarfile
root = Path(sys.argv[1])
assert (root / 'pointer').read_bytes() == b'downloaded main content\n'
for name in ('main', 'extra'):
    with tarfile.open(root / (name + '.tar.gz')) as archive:
        assert archive.extractfile(name + '/pointer').read() == ('downloaded ' + name + ' content\n').encode()
PY
`
			}
			out, err := run(t, dir, payload, tail)
			if mode == "download" || mode == "no pointers" {
				if err != nil {
					t.Fatalf("prepare: %v\n%s", err, out)
				}
				if mode == "download" {
					for _, name := range []string{"main", "extra"} {
						start := strings.Index(string(out), "Source "+name+": LFS download started")
						end := strings.Index(string(out), "Source "+name+": LFS download completed in ")
						export := strings.Index(string(out), "Export 1/2:")
						if start < 0 || end <= start || export <= end {
							t.Fatalf("unexpected LFS/export progress order: %s", out)
						}
					}
				}
				if strings.Contains(string(out), "https://lfs.example") {
					t.Fatalf("progress exposed LFS URL: %s", out)
				}
				if _, err := os.Stat(filepath.Join(dir, "lfs-invoked")); !os.IsNotExist(err) {
					t.Fatalf("plain Git source invoked LFS: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(string(out), "Source main preparation failed") || strings.Contains(string(out), "sensitive LFS diagnostic") {
				t.Fatalf("expected sanitized failure: %v\n%s", err, out)
			}
			if strings.Contains(string(out), "Source plan preparation completed") ||
				(mode == "failed" && strings.Contains(string(out), "LFS download completed")) {
				t.Fatalf("failure logged a successful completion: %s", out)
			}
			if mode == "failed" {
				attempts, readErr := os.ReadFile(filepath.Join(dir, "lfs-main"))
				if readErr != nil || strings.Count(string(attempts), "pull\n") != 10 {
					t.Fatalf("unexpected LFS attempts: %q %v", attempts, readErr)
				}
			}
			if mode == "pointer remains" && !strings.Contains(string(out), "Git LFS content is missing") {
				t.Fatalf("missing pointer diagnostic: %s", out)
			}
			if mode == "disabled" {
				if !strings.Contains(string(out), "enable use_git_lfs") {
					t.Fatalf("missing enablement diagnostic: %s", out)
				}
				if _, err := os.Stat(filepath.Join(dir, "lfs-invoked")); !os.IsNotExist(err) {
					t.Fatalf("disabled LFS was invoked: %v", err)
				}
			}
			for _, path := range []string{"build-started", ".ebs-sources", "rpmbuild/SOURCES"} {
				if _, err := os.Lstat(filepath.Join(dir, path)); !os.IsNotExist(err) {
					t.Fatalf("failure left %s: %v", path, err)
				}
			}
		})
	}
	t.Run("cancel stops Git before cleaning preparation directory", func(t *testing.T) {
		started, release := make(chan struct{}, 1), make(chan struct{})
		blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer blocked.Close()
		defer func() {
			if release != nil {
				close(release)
			}
		}()
		dir := t.TempDir()
		payload := makePayload()
		payload["source_plan"].(map[string]any)["sources"].([]map[string]any)[0]["clone_url"] = blocked.URL + "/repo.git"
		data, _ := json.Marshal(payload)
		if err := os.WriteFile(filepath.Join(dir, "payload.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, "bash")
		cmd.Env = append(env, "TEST_DIR="+dir)
		cmd.Stdin = strings.NewReader(script + `
payload=$TEST_DIR/payload.json
source_dir=$TEST_DIR/source
topdir=$TEST_DIR/rpmbuild
trap 'cancel_source_preparation; exit 143' TERM
prepare_source_plan
touch "$TEST_DIR/build-started"
`)
		var output bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("preparation exited before fetch: %v\n%s", err, output.String())
		case <-ctx.Done():
			t.Fatal("fetch did not start")
		}
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("cancellation succeeded unexpectedly")
			}
		case <-time.After(5 * time.Second):
			close(release)
			release = nil
			_ = cmd.Process.Kill()
			<-done
			t.Fatalf("cancellation failed to stop preparation: %s", output.String())
		}
		for _, name := range []string{".ebs-sources", "build-started"} {
			if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
				t.Fatalf("cancellation left %s: %v\n%s", name, err, output.String())
			}
		}
	})
}

type bootstrapScriptStorage struct {
	object                *ebsv1.Script
	getErr, errorOnCreate error
	race                  bool
	creates               int
}

func (f *bootstrapScriptStorage) New() runtime.Object { return &ebsv1.Script{} }

func (f *bootstrapScriptStorage) Get(context.Context, string, *metav1.GetOptions) (runtime.Object, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.object == nil {
		return nil, apierrors.NewNotFound(ebsv1.Resource("scripts"), "rpmbuild")
	}
	return f.object, nil
}

func (f *bootstrapScriptStorage) Create(_ context.Context, obj runtime.Object, _ rest.ValidateObjectFunc, _ *metav1.CreateOptions) (runtime.Object, error) {
	f.creates++
	if f.errorOnCreate != nil {
		return nil, f.errorOnCreate
	}
	f.object = obj.(*ebsv1.Script)
	if f.race {
		return nil, apierrors.NewAlreadyExists(ebsv1.Resource("scripts"), "rpmbuild")
	}
	return f.object, nil
}

func TestBootstrapScript(t *testing.T) {
	data := []byte("apiVersion: ebs/v1\nkind: Script\nmetadata:\n  name: rpmbuild\nspec:\n  content: |\n    #!/bin/sh\n    echo hello\n")
	for _, race := range []bool{false, true} {
		f := &bootstrapScriptStorage{race: race}
		if err := ensureScript(context.Background(), f, data); err != nil {
			t.Fatal(err)
		}
		if f.object.Name != "rpmbuild" || f.object.Spec.Content != "#!/bin/sh\necho hello\n" {
			t.Fatalf("invalid object: %+v", f.object)
		}
		f.object.Spec.Content = "#!/bin/sh\necho preserve\n"
		if err := ensureScript(context.Background(), f, data); err != nil || f.creates != 1 || f.object.Spec.Content != "#!/bin/sh\necho preserve\n" {
			t.Fatalf("existing object overwritten: %v", err)
		}
	}
	for _, f := range []*bootstrapScriptStorage{{getErr: errors.New("unavailable")}, {errorOnCreate: errors.New("invalid")}} {
		if err := ensureScript(context.Background(), f, data); err == nil {
			t.Fatal("storage error ignored")
		}
	}
	invalid := append(data, "  interpreter: /bin/sh\n"...)
	if err := ensureScript(context.Background(), &bootstrapScriptStorage{}, invalid); err == nil || !strings.Contains(err.Error(), `unknown field "interpreter"`) {
		t.Fatalf("expected unknown interpreter field error, got %v", err)
	}
}

func TestDefaultRpmbuildScriptConfiguresMaven(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script := storage.object.Spec.Content
	for _, expected := range []string{
		"configure_maven root",
		"configure_maven \"$build_user\"",
		"maven_dir=/root/.m2",
		"<mirrorOf>*</mirrorOf>",
		"https://repo.huaweicloud.com/repository/maven/",
	} {
		if !strings.Contains(script, expected) {
			t.Fatalf("default rpmbuild script does not contain %q", expected)
		}
	}
	cmd := exec.Command("bash", "-n")
	cmd.Stdin = strings.NewReader(script)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("default rpmbuild script has invalid bash syntax: %v\n%s", err, output)
	}
}

func fileSigningTestScript(t *testing.T, dir string) string {
	t.Helper()
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, found := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	if !found {
		t.Fatal("default script main call not found")
	}
	return strings.NewReplacer(
		"rpm_dir=/usr/lib/rpm", `rpm_dir="$TEST_DIR/rpm"`,
		"/workspace/rpmbuild", filepath.Join(dir, "rpmbuild"),
		"/run/ebs-signing/client.py", filepath.Join(dir, "client.py"),
	).Replace(script)
}

func runSigningScript(t *testing.T, dir, script string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash")
	cmd.Env = append(os.Environ(), "TEST_DIR="+dir)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(script)
	return cmd.CombinedOutput()
}

func TestDefaultRpmbuildFileSigningShim(t *testing.T) {
	for _, tc := range []struct {
		name, flag, file, kind, key, result string
		wantFailure                         bool
	}{
		{"EFI", "--efi", "kernel image.efi", "efi", "default-x509ee", "ok", false},
		{"kernel", "--kernel", "vmlinuz", "efi", "default-x509ee", "ok", false},
		{"module", "--module", "module.ko", "kernel-module", "openeuler-kernel-module-ee", "ok", false},
		{"IMA", "--ima-digestlist", "digest-list", "ima-digestlist", "openeuler-ima-ee", "ok", false},
		{"denied", "--module", "module.ko", "kernel-module", "openeuler-kernel-module-ee", "denied", true},
		{"empty output", "--efi", "kernel.efi", "efi", "default-x509ee", "empty", true},
		{"unsupported", "--unknown", "module.ko", "", "", "ok", true},
		{"compressed module", "--module", "module.ko.xz", "", "", "ok", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "rpmbuild"), 0755); err != nil {
				t.Fatal(err)
			}
			for path, content := range map[string]string{
				"example.spec": "Name: example\n", tc.file: "original", tc.file + ".sig": "stale",
				"client.py": `import argparse, json, os, pathlib, shutil, sys
p = argparse.ArgumentParser()
p.add_argument('--type')
p.add_argument('--key-name')
p.add_argument('--file')
a = p.parse_args()
pathlib.Path(os.environ['TEST_DIR'], 'request.json').write_text(json.dumps(vars(a)))
if os.environ['TEST_RESULT'] == 'denied':
    sys.exit(2)
shutil.copy2(a.file, a.file + '.sig')
pathlib.Path(a.file + '.sig').write_bytes(b'signed' if os.environ['TEST_RESULT'] == 'ok' else b'')
`,
			} {
				if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0640); err != nil {
					t.Fatal(err)
				}
			}
			script := fileSigningTestScript(t, dir)
			setup := `
spec=$TEST_DIR/example.spec
install_file_signing_compatibility
test -x "$TEST_DIR/rpm/brp-ebs-sign"
sh -n "$TEST_DIR/rpm/brp-ebs-sign"
`
			if output, err := runSigningScript(t, dir, script+setup); err != nil {
				t.Fatalf("install: %v\n%s", err, output)
			}
			cmd := exec.Command("sh", filepath.Join(dir, "rpm/brp-ebs-sign"), tc.flag, filepath.Join(dir, tc.file))
			cmd.Env = append(os.Environ(), "TEST_DIR="+dir, "TEST_RESULT="+tc.result)
			output, err := cmd.CombinedOutput()
			if (err != nil) != tc.wantFailure {
				t.Fatalf("sign: %v\n%s", err, output)
			}
			if tc.wantFailure && cmd.ProcessState.ExitCode() == 2 {
				t.Fatal("legacy permission-fallback code leaked")
			}
			if data, err := os.ReadFile(filepath.Join(dir, tc.file)); err != nil || string(data) != "original" {
				t.Fatalf("input changed: %q %v", data, err)
			}
			_, markerErr := os.Stat(filepath.Join(dir, "rpmbuild/.file-signing-failed"))
			if (markerErr == nil) != tc.wantFailure {
				t.Fatalf("failure marker: %v", markerErr)
			}
			if _, err := runSigningScript(t, dir, script+"\ncheck_file_signing_result\n"); (err != nil) != tc.wantFailure {
				t.Fatalf("failure gate: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(dir, tc.file+".sig"))
			if tc.wantFailure {
				if !os.IsNotExist(err) {
					t.Fatal("failure left a stale signature")
				}
			} else {
				if err != nil || string(data) != "signed" {
					t.Fatalf("signature: %q %v", data, err)
				}
				info, _ := os.Stat(filepath.Join(dir, tc.file+".sig"))
				if info.Mode().Perm() != 0640 {
					t.Fatalf("signature mode: %v", info.Mode())
				}
			}
			if tc.kind != "" {
				data, err := os.ReadFile(filepath.Join(dir, "request.json"))
				if err != nil {
					t.Fatal(err)
				}
				var request map[string]string
				if err := json.Unmarshal(data, &request); err != nil {
					t.Fatal(err)
				}
				if request["type"] != tc.kind || request["key_name"] != tc.key || request["file"] != filepath.Join(dir, tc.file) {
					t.Fatalf("request: %v", request)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "digest-list.ko")); !os.IsNotExist(err) {
				t.Fatal("IMA created an unnecessary KO copy")
			}
		})
	}
}

func TestDefaultRpmbuildModuleSigningProgress(t *testing.T) {
	const original = `#! /bin/bash
sign_module()
{
    sh /usr/lib/rpm/brp-ebs-sign --module $1 &> /dev/null
    mv $1.sig $1
}
sign_module_list()
{
    IFS=$'\n'
    for m in $1; do
        sign_module $m &
    done
    wait
}
moddir=$1
find $moddir -name \*.ko > module_openeuler_unsign.list
row_num=$(wc -l module_openeuler_unsign.list | awk '{print $1}')
for((i=1;i<$row_num;i+=10)); do
    IFS=""
    sign_module_list $(sed -n "$i,$((i+9))p" module_openeuler_unsign.list)
done
exit 0
`
	for _, tc := range []struct {
		name    string
		count   int
		failure bool
		unknown bool
	}{
		{"single module", 1, false, false},
		{"batch boundary", 9, false, false},
		{"full batches", 16, false, false},
		{"failure visible", 11, true, false},
		{"unknown driver", 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sources := filepath.Join(dir, "rpmbuild/SOURCES")
			if err := os.MkdirAll(sources, 0755); err != nil {
				t.Fatal(err)
			}
			modules := filepath.Join(dir, "modules")
			if err := os.Mkdir(modules, 0755); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < tc.count; i++ {
				if err := os.WriteFile(filepath.Join(modules, fmt.Sprintf("module-%02d.ko", i)), []byte("original"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			content := original
			if tc.unknown {
				content = strings.Replace(content, "&> /dev/null", "2>/dev/null", 1)
			}
			path := filepath.Join(sources, "sign-modules-openeuler")
			for name, value := range map[string]string{path: content, filepath.Join(dir, "example.spec"): "Name: kernel\n"} {
				if err := os.WriteFile(name, []byte(value), 0644); err != nil {
					t.Fatal(err)
				}
			}
			output, err := runSigningScript(t, dir, fileSigningTestScript(t, dir)+"\nspec=$TEST_DIR/example.spec\ninstall_file_signing_compatibility\n")
			if (err != nil) != tc.unknown {
				t.Fatalf("install: %v\n%s", err, output)
			}
			if tc.unknown {
				data, _ := os.ReadFile(path)
				if string(data) != content {
					t.Fatal("unknown driver partially modified")
				}
				return
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			stub := "#!/bin/sh\ncp -- \"$2\" \"$2.sig\"\nprintf signed >> \"$2.sig\"\n"
			if tc.failure {
				stub = "#!/bin/sh\nif [ \"$2\" = \"$(head -n 1 module_openeuler_unsign.list)\" ]; then echo SigningFailed >&2; exit 1; fi\ncp -- \"$2\" \"$2.sig\"\n"
			}
			if err := os.WriteFile(filepath.Join(dir, "signer"), []byte(stub), 0700); err != nil {
				t.Fatal(err)
			}
			driver := strings.ReplaceAll(string(data), "/usr/lib/rpm/brp-ebs-sign", filepath.Join(dir, "signer"))
			output, err = runSigningScript(t, dir, "set -- \"$TEST_DIR/modules\"\n"+driver)
			if (err != nil) != tc.failure {
				t.Fatalf("sign: %v\n%s", err, output)
			}
			if tc.failure {
				if !strings.Contains(string(output), "SigningFailed") || !strings.Contains(string(output), "Module signing batch failed") ||
					strings.Contains(string(output), "Module signing batch completed") {
					t.Fatalf("failure hidden or reported as success: %s", output)
				}
				return
			}
			if !strings.Contains(string(output), fmt.Sprintf("Module signing batch completed: %d/%d", tc.count, tc.count)) ||
				!strings.Contains(string(output), "batch-size=8") ||
				strings.Count(string(output), "Module signing batch completed") != (tc.count+7)/8 {
				t.Fatalf("missing batch progress: %s", output)
			}
			for i := 0; i < tc.count; i++ {
				data, err := os.ReadFile(filepath.Join(modules, fmt.Sprintf("module-%02d.ko", i)))
				if err != nil || string(data) != "originalsigned" {
					t.Fatalf("module %d not signed: %q %v", i, data, err)
				}
			}
		})
	}
}

func TestDefaultRpmbuildReplacesOnlyKnownKernelSigningProbe(t *testing.T) {
	const probe = `%define openEuler_check_EBS_perm openEuler_has_sign_perm=0 \
echo "" >> test_openEuler_sign.ko \
sh /usr/lib/rpm/brp-ebs-sign --module test_openEuler_sign.ko || \
[ $? -ne 2 ] && openEuler_has_sign_perm=1 \
%global flag_openEuler_has_sign_perm $openEuler_has_sign_perm \
rm -f test_openEuler_sign.ko test_openEuler_sign.ko.sig
`
	const prefix = "Name: kernel-signing-test\nVersion: 1\nRelease: 1\nSummary: signing test\nLicense: MIT\n"
	const suffix = `%description
signing test
%build
%{openEuler_check_EBS_perm}
test "$openEuler_has_sign_perm" -eq 1
%install
%{openEuler_check_EBS_perm}
test %flag_openEuler_has_sign_perm -eq 1
# The original spec remains responsible for decompression and consuming .sig.
gunzip -c image.gz > image.efi
sh /usr/lib/rpm/brp-ebs-sign --efi image.efi
mv image.efi.sig image.efi
gzip -c image.efi > image.gz
`
	for _, mode := range []string{"known", "unknown", "duplicate", "ordinary"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			content := prefix + probe + suffix
			switch mode {
			case "unknown":
				content = strings.Replace(content, "openEuler_has_sign_perm=0", "openEuler_has_sign_perm=9", 1)
			case "duplicate":
				content = prefix + probe + probe + suffix
			case "ordinary":
				content = prefix + "%description\nordinary package\n"
			}
			path := filepath.Join(dir, "kernel.spec")
			if err := os.WriteFile(path, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "source.spec"), []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
			output, err := runSigningScript(t, dir, fileSigningTestScript(t, dir)+"\nspec=$TEST_DIR/kernel.spec\ninstall_file_signing_compatibility\n")
			wantFailure := mode == "unknown" || mode == "duplicate"
			if (err != nil) != wantFailure {
				t.Fatalf("adapt: %v\n%s", err, output)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "known" && string(data) != content {
				t.Fatal("unrelated or unrecognized spec changed")
			}
			if source, err := os.ReadFile(filepath.Join(dir, "source.spec")); err != nil || string(source) != content {
				t.Fatal("source spec changed")
			}
			if mode == "known" {
				if strings.Contains(string(data), "test_openEuler_sign.ko") || !strings.HasSuffix(string(data), suffix) {
					t.Fatal("probe remains or real signing changed")
				}
				if _, err := exec.LookPath("rpmspec"); err != nil {
					t.Skip("rpmspec is required for macro expansion verification")
				}
				cmd := exec.Command("rpmspec", "-P", path)
				expanded, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("macro expansion: %v\n%s", err, expanded)
				}
				for _, expected := range []string{`test "$openEuler_has_sign_perm" -eq 1`, "test $openEuler_has_sign_perm -eq 1"} {
					if !strings.Contains(string(expanded), expected) {
						t.Fatalf("expanded spec misses %q:\n%s", expected, expanded)
					}
				}
			}
		})
	}
}

func TestDefaultRpmbuildSigningShimRunsAsNonRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root to launch the helper with a different UID")
	}
	dir, err := os.MkdirTemp("", "ebs-signing-shim-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	topdir := filepath.Join(dir, "rpmbuild")
	if err := os.Mkdir(topdir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(topdir, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		"example.spec": "Name: example\n",
		"client.py":    "import pathlib, sys\npathlib.Path(sys.argv[-1] + '.sig').write_bytes(b'signed')\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	input := filepath.Join(topdir, "module.ko")
	if err := os.WriteFile(input, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	if output, err := runSigningScript(t, dir, fileSigningTestScript(t, dir)+"\nspec=$TEST_DIR/example.spec\ninstall_file_signing_compatibility\n"); err != nil {
		t.Fatalf("install: %v\n%s", err, output)
	}
	cmd := exec.Command("sh", filepath.Join(dir, "rpm/brp-ebs-sign"), "--module", input)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("non-root signing: %v\n%s", err, output)
	}
	if data, err := os.ReadFile(input + ".sig"); err != nil || string(data) != "signed" {
		t.Fatalf("non-root result: %q %v", data, err)
	}
}

func TestDefaultRpmbuildSigningFailureBlocksCollection(t *testing.T) {
	for _, failed := range []bool{false, true} {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "rpmbuild"), 0755); err != nil {
			t.Fatal(err)
		}
		setup := fmt.Sprintf(`
check_environment() { :; }
load_payload() { :; }
create_build_command() { :; }
configure_rpm_macros() { :; }
prepare_sources() { :; }
cleanup_source_dir() { :; }
configure_repositories() { :; }
install_build_dependencies() { echo dependencies >> "$TEST_DIR/calls"; }
install_file_signing_compatibility() { echo signing-shim >> "$TEST_DIR/calls"; }
adapt_package_sources() { :; }
download_source_files() { :; }
archive_source_directories() { :; }
build_rpm() {
  echo build >> "$TEST_DIR/calls"
  if %t; then : > "$topdir/.file-signing-failed"; fi
  return 0
}
collect_artifacts() { echo collect >> "$TEST_DIR/calls"; }
check_installation() { echo install >> "$TEST_DIR/calls"; }
main
`, failed)
		output, err := runSigningScript(t, dir, fileSigningTestScript(t, dir)+setup)
		if (err != nil) != failed {
			t.Fatalf("build: %v\n%s", err, output)
		}
		data, err := os.ReadFile(filepath.Join(dir, "calls"))
		want := "dependencies\nsigning-shim\nbuild\n"
		if !failed {
			want += "collect\ninstall\n"
		}
		if err != nil || string(data) != want {
			t.Fatalf("calls: %q %v", data, err)
		}
	}
}

func TestDefaultRpmbuildScriptReadsSourceFields(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script := storage.object.Spec.Content
	mainCall := strings.LastIndex(script, "\nmain \"$@\"")
	if mainCall < 0 {
		t.Fatal("default script main call not found")
	}
	script = script[:mainCall] + "\npayload=$TEST_PAYLOAD\nload_payload\nprintf '%s\\n' \"$clone_url\" \"$origin_ref\" \"$commit_id\"\n"
	const cloneURL = "https://git.example/repositories/example.git"
	commitID := strings.Repeat("a", 40)
	for _, test := range []struct {
		name    string
		ref     any
		wantErr bool
	}{
		{name: "branch", ref: "refs/heads/openEuler-24.03-LTS-Next"},
		{name: "tag", ref: "refs/tags/v1"},
		{name: "PR", ref: "refs/merge-requests/501/head"},
		{name: "empty", ref: ""},
		{name: "missing"},
		{name: "not evaluated", ref: "refs/heads/$(exit 99)"},
		{name: "invalid type", ref: true, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fields := map[string]any{
				"clone_url":      cloneURL,
				"origin_url":     "https://atomgit.com/src-openeuler/example.git",
				"commit_id":      commitID,
				"package_name":   "example",
				"spec_file_name": "example.spec",
			}
			if test.ref != nil {
				fields["origin_ref"] = test.ref
			}
			data, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			payloadPath := filepath.Join(t.TempDir(), "payload.json")
			if err := os.WriteFile(payloadPath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash")
			cmd.Stdin = strings.NewReader(script)
			cmd.Env = append(os.Environ(), "TEST_PAYLOAD="+payloadPath)
			output, err := cmd.CombinedOutput()
			if test.wantErr {
				if err == nil || !strings.Contains(string(output), "payload.origin_ref must be a string") {
					t.Fatalf("invalid origin_ref: %v\n%s", err, output)
				}
				return
			}
			if err != nil {
				t.Fatalf("load payload: %v\n%s", err, output)
			}
			ref, _ := test.ref.(string)
			if want := cloneURL + "\n" + ref + "\n" + commitID + "\n"; string(output) != want {
				t.Fatalf("source fields = %q, want %q", output, want)
			}
		})
	}
}

func TestDefaultRpmbuildScriptBuildCommand(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, found := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	if !found {
		t.Fatal("default script main call not found")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, ".build.command")
	if err := os.WriteFile(path, []byte("stale.spec\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script = strings.ReplaceAll(script, "/.build.command", path)
	cmd := exec.Command("bash")
	cmd.Env = append(os.Environ(), "TEST_COMMAND="+path)
	cmd.Stdin = strings.NewReader(script + `
umask 077
spec_file=gdb.spec
package_name=different-repository-name
create_build_command
# Match the exclusion check used by gcc_secure, without invoking a compiler.
cat "$TEST_COMMAND" | grep -E 'gcc.spec|gdb.spec' >/dev/null
`)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create build command: %v\n%s", err, output)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "gdb.spec\n" {
		t.Fatalf("build command = %q, %v", data, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("build command must be readable by the non-root build user: %v, %v", info, err)
	}
}

func TestDefaultRpmbuildBuildUID(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, _ := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	for _, tc := range []struct {
		name, uid, current, want string
		fail                     bool
	}{
		{"create", "20001", "", "add:20001 run:20001", false},
		{"reuse", "20001", "20001", "run:20001", false},
		{"change", "20001", "1000", "modify:20001 run:20001", false},
		{"disabled", "", "", "add:auto run:1000", false},
		{"disabled-reuse", "", "1001", "run:1001", false},
		{"root", "missing", "", "root", false},
		{"missing-create", "missing", "", "add:auto run:1000", false},
		{"missing-reuse", "missing", "1001", "run:1001", false},
		{"create-conflict", "20002", "", "useradd: UID already in use", true},
		{"change-conflict", "20002", "1000", "usermod: UID already in use", true},
		{"root-alias", "20001", "0", "refusing root", true},
		{"symlink", "20001", "1000", "unexpected symlink", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			localScript := strings.ReplaceAll(script, "/home/", dir+"/home/")
			cmd := exec.Command("bash")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "TEST_CASE="+tc.name, "EBS_BUILD_UID="+tc.uid, "ACCOUNT="+tc.current)
			cmd.Stdin = strings.NewReader(localScript + `
topdir=$PWD/rpmbuild
spec=demo.spec
use_root=false
if [[ "$TEST_CASE" == root ]]; then use_root=true; fi
if [[ "$TEST_CASE" == symlink ]]; then ln -s "$PWD" "$topdir"; fi
if [[ "$EBS_BUILD_UID" == missing ]]; then unset EBS_BUILD_UID; fi
id() {
  [[ "$2" == eulermaker && -n "$ACCOUNT" ]] || return 1
  echo "$ACCOUNT"
}
useradd() {
  if [[ "$2" == 20002 ]]; then echo "useradd: UID already in use" >&2; return 4; fi
  if [[ "$1" == --uid ]]; then ACCOUNT=$2; printf 'add:%s ' "$2"
  else ACCOUNT=1000; printf 'add:auto '; fi
}
usermod() {
  [[ "$1" == -u && "$3" == eulermaker ]]
  if [[ "$2" == 20002 ]]; then echo "usermod: UID already in use" >&2; return 4; fi
  ACCOUNT=$2
  printf 'modify:%s ' "$2"
}
chown() { [[ "$*" == *eulermaker* ]]; }
configure_maven() { :; }
configure_rpm_macros() { :; }
rpmbuild() { echo root; }
runuser() { [[ "$1 $2 $3 $4" == '-u eulermaker -- rpmbuild' ]]; echo "run:$ACCOUNT"; }
build_rpm
`)
			out, err := cmd.CombinedOutput()
			got := strings.TrimSpace(string(out))
			if (err != nil) != tc.fail || tc.fail && !strings.Contains(got, tc.want) || !tc.fail && got != tc.want {
				t.Fatalf("build_rpm = %q, %v; want %q (fail=%t)", got, err, tc.want, tc.fail)
			}
		})
	}
}

func TestDefaultRpmbuildScriptLoadsMacros(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, found := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	if !found {
		t.Fatal("default script main call not found")
	}
	const defaults = "%image_macro preserved"
	macros := []string{"%_vendor openEuler", "%dist .oe2403sp3", "", "%literal $(touch must-not-exist)", "%multiline first\\\nsecond"}
	for _, useRoot := range []bool{true, false} {
		for _, mode := range []string{"configured", "missing", "null", "empty"} {
			t.Run(fmt.Sprintf("root=%t/%s", useRoot, mode), func(t *testing.T) {
				dir := t.TempDir()
				fields := map[string]any{
					"clone_url": "https://git.example/repo.git", "commit_id": strings.Repeat("a", 40),
					"spec_file_name": "example.spec", "package_name": "example", "use_root": useRoot,
					"unuse_gcc_secure": true,
				}
				want := defaults
				switch mode {
				case "configured":
					fields["macros"] = macros
					want += "\n" + strings.Join(macros, "\n") + "\n"
				case "null":
					fields["macros"] = nil
				case "empty":
					fields["macros"] = []string{}
				}
				data, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				for path, content := range map[string]string{
					"payload.json": string(data), "expected": want,
					"root/.rpmmacros": defaults, "home/eulermaker/.rpmmacros": defaults,
				} {
					fullPath := filepath.Join(dir, path)
					if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(fullPath, []byte(content), 0600); err != nil {
						t.Fatal(err)
					}
				}
				setup := `
payload=$TEST_DIR/payload.json
topdir=$TEST_DIR/rpmbuild
spec=$TEST_DIR/example.spec
macro_home=$TEST_DIR/root
EBS_BUILD_UID=
check_environment() { :; }
prepare_sources() { :; }
install_file_signing_compatibility() { :; }
configure_repositories() { dnf_args=(); }
configure_maven() { :; }
archive_source_directories() { :; }
collect_artifacts() { :; }
check_installation() { :; }
id() { echo 1000; }
chown() { :; }
verify_macros() { cmp "$TEST_DIR/expected" "$macro_home/.rpmmacros"; }
dnf() { verify_macros; echo dnf >> "$TEST_DIR/calls"; }
rpmspec() { verify_macros; echo rpmspec >> "$TEST_DIR/calls"; }
rpmbuild() { verify_macros; echo rpmbuild >> "$TEST_DIR/calls"; }
runuser() { test "$1 $2 $3" = '-u eulermaker --'; shift 3; (macro_home=$TEST_DIR/home/eulermaker; "$@"); }
main
`
				// Redirect both user homes; no real users, RPM installation or host files are changed.
				localScript := strings.ReplaceAll(script, "/root", dir+"/root")
				localScript = strings.ReplaceAll(localScript, "/.build.command", dir+"/.build.command")
				localScript = strings.ReplaceAll(localScript, "/home/", dir+"/home/")
				localScript = strings.ReplaceAll(localScript, "/workspace/source", dir+"/source")
				cmd := exec.Command("bash")
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "TEST_DIR="+dir)
				cmd.Stdin = strings.NewReader(localScript + setup)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("load RPM macros: %v\n%s", err, output)
				}
				calls, err := os.ReadFile(filepath.Join(dir, "calls"))
				if err != nil || string(calls) != "dnf\ndnf\nrpmspec\nrpmbuild\n" {
					t.Fatalf("build calls = %q: %v", calls, err)
				}
				if _, err := os.Stat(filepath.Join(dir, "must-not-exist")); !os.IsNotExist(err) {
					t.Fatalf("macro was evaluated by the shell: %v", err)
				}
			})
		}
	}
}

func TestDefaultRpmbuildScriptRejectsMalformedMacros(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, found := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	if !found {
		t.Fatal("default script main call not found")
	}
	for _, payload := range []string{`{"macros":"%dist .test"}`, `{"macros":["%dist .test",1]}`} {
		t.Run(payload, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "payload.json"), []byte(payload), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash")
			cmd.Env = append(os.Environ(), "TEST_DIR="+dir)
			cmd.Stdin = strings.NewReader(script + "\npayload=$TEST_DIR/payload.json\nconfigure_rpm_macros \"$TEST_DIR\"\n")
			if output, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(output), "payload.macros must be an array of strings") {
				t.Fatalf("malformed macros: %v\n%s", err, output)
			}
			if _, err := os.Stat(filepath.Join(dir, ".rpmmacros")); !os.IsNotExist(err) {
				t.Fatalf("macros partially written: %v", err)
			}
		})
	}
}

func TestDefaultRpmbuildScriptCleansClonedSources(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, found := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	if !found {
		t.Fatal("default script main call not found")
	}
	for _, mode := range []string{"success", "clone-failed", "adapt-failed", "build-failed", "terminated"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			setup := `
check_environment() { :; }
load_payload() { :; }
create_build_command() { :; }
configure_rpm_macros() { :; }
prepare_sources() {
  mkdir -p "$source_dir/.git/objects" "$TEST_DIR/rpmbuild/SOURCES" "$TEST_DIR/results"
  printf source > "$source_dir/example.spec"
  printf object > "$source_dir/.git/objects/data"
  printf preserve > "$TEST_DIR/results/package.rpm"
  ln -s "$TEST_DIR/results" "$source_dir/outside"
  if [[ "$TEST_MODE" == clone-failed ]]; then return 17; fi
  if [[ "$TEST_MODE" == terminated ]]; then kill -TERM $$; fi
  cp "$source_dir/example.spec" "$TEST_DIR/rpmbuild/SOURCES/example.spec"
}
configure_repositories() { :; }
install_build_dependencies() { :; }
install_file_signing_compatibility() { :; }
adapt_package_sources() {
  test -s "$source_dir/.git/objects/data"
  if [[ "$TEST_MODE" == adapt-failed ]]; then return 19; fi
}
download_source_files() {
  test -z "$(find "$source_dir" -mindepth 1 -print -quit)"
  test -s "$TEST_DIR/rpmbuild/SOURCES/example.spec"
}
archive_source_directories() { :; }
build_rpm() { if [[ "$TEST_MODE" == build-failed ]]; then return 23; fi; }
collect_artifacts() { :; }
check_installation() { :; }
main
`
			cmd := exec.Command("bash")
			cmd.Env = append(os.Environ(), "TEST_DIR="+dir, "TEST_MODE="+mode)
			cmd.Stdin = strings.NewReader(strings.ReplaceAll(script, "/workspace/source", dir+"/source") + setup)
			output, err := cmd.CombinedOutput()
			wantExit := map[string]int{"success": 0, "clone-failed": 17, "adapt-failed": 19, "build-failed": 23, "terminated": 143}[mode]
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != wantExit {
				t.Fatalf("exit = %v, want %d: %v\n%s", cmd.ProcessState, wantExit, err, output)
			}
			entries, err := os.ReadDir(filepath.Join(dir, "source"))
			if err != nil || len(entries) != 0 {
				t.Fatalf("source directory not empty: %v, %v", entries, err)
			}
			if data, err := os.ReadFile(filepath.Join(dir, "results", "package.rpm")); err != nil || string(data) != "preserve" {
				t.Fatalf("artifact outside source changed: %q, %v", data, err)
			}
		})
	}
}

func TestDefaultRpmbuildScriptAdaptsPackageSources(t *testing.T) {
	for _, tool := range []string{"git", "tar", "bzip2"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s required: %v", tool, err)
		}
	}
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, found := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	if !found {
		t.Fatal("default script main call not found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com", "GIT_TERMINAL_PROMPT=0")
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	newRepo := func(name string, files map[string]string) (string, string) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), name)
		run("git", "init", "--initial-branch=release", dir)
		for path, content := range files {
			write(filepath.Join(dir, path), content)
		}
		run("git", "-C", dir, "add", ".")
		run("git", "-C", dir, "commit", "-m", "fixture")
		commit := run("git", "-C", dir, "rev-parse", "HEAD")
		run("git", "-C", dir, "tag", "v1")
		run("git", "-C", dir, "update-ref", "refs/merge-requests/501/head", commit)
		return dir, commit
	}
	kernel, kernelCommit := newRepo("kernel", map[string]string{"kernel.c": "kernel source", ".gitignore": "ignored"})
	// No test may contact the public source hosts.
	env = append(env, "GIT_ALLOW_PROTOCOL=file", "GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=url.file://"+kernel+".insteadOf",
		"GIT_CONFIG_VALUE_0=https://gitcode.com/openeuler/kernel.git")
	for _, test := range []struct {
		name, pkg, ref, kernelRef, origin, wantError string
		skip                                         bool
	}{
		{name: "kernel tag", pkg: "kernel", kernelRef: "v1"},
		{name: "kernel SHA", pkg: "kernel", kernelRef: kernelCommit},
		{name: "kernel short SHA", pkg: "kernel", kernelRef: kernelCommit[:12]},
		{name: "kernel branch", pkg: "kernel", kernelRef: "refs/heads/release"},
		{name: "kata-containers-go has no legacy adaptation", pkg: "kata-containers-go", ref: "refs/heads/release", skip: true},
		{name: "kata-containers-go needs no legacy ref", pkg: "kata-containers-go", skip: true},
		{name: "kuasar has no legacy adaptation", pkg: "kuasar", ref: "refs/heads/release", skip: true},
		{name: "kuasar needs no legacy ref", pkg: "kuasar", skip: true},
		{name: "missing SOURCE", pkg: "kernel", wantError: "SOURCE"},
		{name: "invalid SOURCE", pkg: "kernel", kernelRef: "--upload-pack=evil", wantError: "invalid source repository reference"},
		{name: "kata-containers has no legacy adaptation", pkg: "kata-containers", ref: "refs/heads/release", skip: true},
		{name: "kata-containers needs no legacy ref", pkg: "kata-containers", skip: true},
		{name: "ordinary package", pkg: "example", skip: true},
		{name: "kunpeng kernel", pkg: "kernel", origin: "https://example.com/kunpengcompute/kernel", skip: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			source := filepath.Join(dir, "source")
			topdir := filepath.Join(dir, "rpmbuild")
			write(filepath.Join(topdir, "SOURCES", "existing"), "preserve")
			const cloneScript = "#!/bin/sh\necho unexpected online clone >&2\nexit 99\n"
			write(filepath.Join(source, "kata_integration_clone"), cloneScript)
			clonePath := filepath.Join(topdir, "SOURCES", "kata_integration_clone")
			write(clonePath, cloneScript)
			write(filepath.Join(source, "pinned.txt"), "pinned package source")
			write(filepath.Join(source, ".git", "config"), "not archived")
			write(filepath.Join(source, "patches", "fix.patch"), "kernel patch")
			if test.kernelRef != "" {
				write(filepath.Join(source, "SOURCE"), test.kernelRef+"\n")
			}
			cmd := exec.CommandContext(ctx, "bash")
			cmd.Env = append(append([]string{}, env...), "TEST_DIR="+dir, "TEST_PACKAGE="+test.pkg,
				"TEST_REF="+test.ref, "TEST_ORIGIN="+test.origin)
			setup := `
source_dir=$TEST_DIR/source
topdir=$TEST_DIR/rpmbuild
package_name=$TEST_PACKAGE
origin_ref=$TEST_REF
origin_url=$TEST_ORIGIN
`
			cmd.Stdin = strings.NewReader(script + setup + "\nadapt_package_sources\n")
			out, err := cmd.CombinedOutput()
			if test.wantError != "" {
				if err == nil || !strings.Contains(string(out), test.wantError) {
					t.Fatalf("adapt: %v\n%s", err, out)
				}
			} else if err != nil {
				t.Fatalf("adapt: %v\n%s", err, out)
			}
			if paths, err := filepath.Glob(filepath.Join(topdir, ".source-adapt.*")); err != nil || len(paths) != 0 {
				t.Fatalf("temporary source repositories remain: %v, %v", paths, err)
			}
			if data, err := os.ReadFile(clonePath); err != nil || string(data) != cloneScript {
				t.Fatalf("clone helper changed: %q, %v", data, err)
			}
			if data, err := os.ReadFile(filepath.Join(source, "kata_integration_clone")); err != nil || string(data) != cloneScript {
				t.Fatalf("original checkout helper changed: %q, %v", data, err)
			}
			if test.skip {
				entries, err := os.ReadDir(filepath.Join(topdir, "SOURCES"))
				if err != nil || len(entries) != 2 || entries[0].Name() != "existing" {
					t.Fatalf("unexpected source changes: %v, %v", entries, err)
				}
				return
			}
			if test.wantError != "" {
				return
			}
			archives := map[string]map[string]string{"kernel.tar.gz": {"kernel/kernel.c": "kernel source"}}
			archives["patches.tar.bz2"] = map[string]string{"patches/fix.patch": "kernel patch"}
			for name, contents := range archives {
				path := filepath.Join(topdir, "SOURCES", name)
				listing := run("tar", "-tf", path)
				if strings.Contains(listing, ".git") {
					t.Fatalf("unexpected archive contents in %s: %s", name, listing)
				}
				for member, want := range contents {
					if got := run("tar", "-xOf", path, member); got != want {
						t.Fatalf("%s:%s = %q, want %q", name, member, got, want)
					}
				}
			}
			if _, err := os.Stat(filepath.Join(source, ".git", "config")); err != nil {
				t.Fatalf("adaptation changed the pinned checkout: %v", err)
			}

		})
	}
}

func TestDefaultRpmbuildScriptDownloadsResolvedSources(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, found := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	if !found {
		t.Fatal("default script main call not found")
	}
	for _, tc := range []struct {
		name                    string
		parseExit, downloadExit int
		wantExit                int
	}{
		{name: "skip unresolved and continue"},
		{name: "spec parsing failure", parseExit: 17, wantExit: 17},
		{name: "resolved download failure", downloadExit: 22, wantExit: 22},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			setup := `
topdir=$TEST_DIR/rpmbuild
spec=$TEST_DIR/example.spec
mkdir -p "$topdir/SOURCES"
touch "$topdir/SOURCES/cached.tar.gz"
rpmspec() {
  printf '%s\n' \
    'Source0: https://example.com/%{undefined}/source.tar.gz' \
    'Source1: https://example.com/source-%{undefined}.tar.gz' \
    'Patch0: https://example.com/fix.patch?ref=%{undefined}' \
    'Source2: https://example.com/cached.tar.gz' \
    'Source3: https://example.com/source%20archive.tar.gz' \
    'Patch1: https://example.com/fix.patch'
  return "$TEST_PARSE_EXIT"
}
curl() {
  printf '%s\n' "${@: -1}" >> "$TEST_DIR/downloads"
  return "$TEST_DOWNLOAD_EXIT"
}
download_source_files
`
			cmd := exec.Command("bash")
			cmd.Env = append(os.Environ(), "TEST_DIR="+dir,
				fmt.Sprintf("TEST_PARSE_EXIT=%d", tc.parseExit), fmt.Sprintf("TEST_DOWNLOAD_EXIT=%d", tc.downloadExit))
			cmd.Stdin = strings.NewReader(script + setup)
			output, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.wantExit {
				t.Fatalf("exit = %v, want %d: %v\n%s", cmd.ProcessState, tc.wantExit, err, output)
			}
			downloads, readErr := os.ReadFile(filepath.Join(dir, "downloads"))
			if tc.parseExit != 0 {
				if !os.IsNotExist(readErr) {
					t.Fatalf("download attempted after spec parsing failure: %q, %v", downloads, readErr)
				}
				return
			}
			want := "https://example.com/source%20archive.tar.gz\n"
			if tc.downloadExit == 0 {
				want += "https://example.com/fix.patch\n"
			}
			if readErr != nil || string(downloads) != want {
				t.Fatalf("downloads = %q, want %q: %v", downloads, want, readErr)
			}
			if strings.Count(string(output), "skipping source download with an unexpanded RPM macro:") != 3 {
				t.Fatalf("missing skipped-source warnings: %s", output)
			}
		})
	}
}

func TestDefaultRpmbuildScriptFetchesPRCommit(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, found := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	if !found {
		t.Fatal("default script main call not found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com", "GIT_TERMINAL_PROMPT=0")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	origin := filepath.Join(t.TempDir(), "origin")
	git("init", "--initial-branch=main", origin)
	git("-C", origin, "commit", "--allow-empty", "-m", "base")
	git("-C", origin, "checkout", "-b", "pr")
	if err := os.WriteFile(filepath.Join(origin, "example.spec"), []byte("Name: example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("-C", origin, "add", "example.spec")
	git("-C", origin, "commit", "-m", "PR source")
	commit := git("-C", origin, "rev-parse", "HEAD")
	git("-C", origin, "update-ref", "refs/merge-requests/501/head", commit)
	git("-C", origin, "checkout", "main")
	git("-C", origin, "branch", "-D", "pr")

	for _, lfs := range []string{"false", "true"} {
		t.Run("lfs="+lfs, func(t *testing.T) {
			dir := t.TempDir()
			// Use a real transport clone; local clones would copy unrequested PR objects too.
			setup := `
source_dir=$TEST_DIR/source
topdir=$TEST_DIR/rpmbuild
clone_url=$TEST_ORIGIN
commit_id=$TEST_COMMIT
package_name=example
spec_file=example.spec
use_git_lfs=$TEST_LFS
git() {
  if [[ "$1" == lfs && "$2" == version ]]; then return 0; fi
  if [[ "$1" == clone ]]; then
    if [[ "$use_git_lfs" == true ]]; then
      test "$4" = https://atomgit.com/src-openeuler/example.git
      test "$GIT_LFS_SKIP_SMUDGE" = 1
    fi
    command git clone --no-checkout -- "$TEST_ORIGIN" "$source_dir"
    if command git -C "$source_dir" cat-file -e "$commit_id^{commit}" 2>/dev/null; then
      echo 'test requires a PR-only commit absent from clone' >&2
      exit 1
    fi
  elif [[ "$3" == lfs && "$4" == pull ]]; then
    test "$(command git -C "$source_dir" rev-parse HEAD)" = "$commit_id"
    touch "$TEST_DIR/lfs-pulled"
  else
    if [[ "$use_git_lfs" == true && "$3" == checkout ]]; then test "$GIT_LFS_SKIP_SMUDGE" = 1; fi
    command git "$@"
  fi
}
prepare_sources
`
			cmd := exec.CommandContext(ctx, "bash")
			cmd.Env = append(env, "TEST_DIR="+dir, "TEST_ORIGIN=file://"+origin, "TEST_COMMIT="+commit, "TEST_LFS="+lfs)
			cmd.Stdin = strings.NewReader(strings.Replace(script, "/results/packages", "\"$TEST_DIR/results/packages\"", 1) + setup)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("prepare sources: %v\n%s", err, out)
			}
			if head := git("-C", filepath.Join(dir, "source"), "rev-parse", "HEAD"); head != commit {
				t.Fatalf("HEAD = %s, want %s", head, commit)
			}
			if _, err := os.Stat(filepath.Join(dir, "rpmbuild", "SPECS", "example.spec")); err != nil {
				t.Fatal(err)
			}
			if lfs == "true" {
				if _, err := os.Stat(filepath.Join(dir, "lfs-pulled")); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestDefaultRpmbuildLFSRetries(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, _ := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	for _, tc := range []struct {
		mode                string
		successAt, attempts int
	}{
		{"explicit", 2, 2},
		{"explicit", 11, 10},
		{"smudge", 10, 10},
		{"smudge", 11, 10},
		{"checkout-error", 0, 0},
	} {
		t.Run(fmt.Sprintf("%s-%d", tc.mode, tc.successAt), func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command("bash")
			cmd.Env = append(os.Environ(), "TEST_DIR="+dir, "MODE="+tc.mode, fmt.Sprintf("SUCCESS_AT=%d", tc.successAt))
			cmd.Stdin = strings.NewReader(script + `
source_dir=$TEST_DIR/source
commit_id=abc
unset GIT_LFS_SKIP_SMUDGE
if [[ "$MODE" == smudge ]]; then
  export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
  git init -q "$TEST_DIR/origin"
  echo 'z.tar filter=lfs' > "$TEST_DIR/origin/.gitattributes"
  echo pointer > "$TEST_DIR/origin/z.tar"
  git -C "$TEST_DIR/origin" add .
  git -C "$TEST_DIR/origin" -c user.name=test -c user.email=test@example.org commit -qm source
  git clone -qn "$TEST_DIR/origin" "$source_dir"
  commit_id=$(git -C "$source_dir" rev-parse HEAD)
  git -C "$source_dir" config filter.lfs.required true
  git -C "$source_dir" config filter.lfs.smudge 'if test "$GIT_LFS_SKIP_SMUDGE" = 1; then cat; else echo attempt >> "$TEST_DIR/calls"; exit 1; fi'
fi
sleep() { echo wait >> "$TEST_DIR/waits"; }
git() {
  case "$3" in
    cat-file) return 0 ;;
    checkout)
      if [[ "$MODE" == checkout-error ]]; then return 1; fi
      command git "$@" ;;
    lfs)
      echo attempt >> "$TEST_DIR/calls"
      echo 'sensitive LFS diagnostic' >&2
      [[ "$4" == pull && $(wc -l < "$TEST_DIR/calls") -eq "$SUCCESS_AT" ]] ;;
    *) exit 2 ;;
  esac
}
if [[ "$MODE" == explicit ]]; then
  pull_source_lfs 1
else
  checkout_source_commit
fi
`)
			out, err := cmd.CombinedOutput()
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			waits, _ := os.ReadFile(filepath.Join(dir, "waits"))
			if (err == nil) != (tc.successAt > 0 && tc.successAt <= 10) ||
				strings.Count(string(calls), "attempt\n") != tc.attempts ||
				strings.Count(string(waits), "wait\n") != max(0, tc.attempts-1) ||
				strings.Contains(string(out), "sensitive") {
				t.Fatalf("calls=%q waits=%q err=%v output=%s", calls, waits, err, out)
			}
		})
	}
}

func TestDefaultRpmbuildScriptCommitFetchRetries(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, found := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	if !found {
		t.Fatal("default script main call not found")
	}
	for _, tc := range []struct {
		name               string
		available          string
		failures, attempts int
		wantError          bool
	}{
		{name: "already present", available: "true", attempts: 0},
		{name: "transient fetch failure", available: "false", failures: 1, attempts: 2},
		{name: "fetch exhausted", available: "false", failures: 3, attempts: 3, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := fmt.Sprintf(`
source_dir=unused
commit_id=%s
available=%s
attempts=0
git() {
  case "$3" in
    cat-file) [[ "$available" == true ]] ;;
    fetch)
      test "$6" = "$commit_id"
      attempts=$((attempts + 1))
      echo fetch
      if (( attempts <= %d )); then return 1; fi
      available=true
      ;;
    checkout) test "$5" = "$commit_id"; echo checked-out ;;
    *) exit 1 ;;
  esac
}
sleep() { :; }
checkout_source_commit
`, strings.Repeat("a", 40), tc.available, tc.failures)
			cmd := exec.Command("bash")
			cmd.Stdin = strings.NewReader(script + setup)
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.wantError || strings.Count(string(out), "fetch\n") != tc.attempts {
				t.Fatalf("checkout result: %v\n%s", err, out)
			}
			if strings.Contains(string(out), "checked-out") == tc.wantError {
				t.Fatalf("unexpected checkout after fetch: %s", out)
			}
		})
	}
}

func TestDefaultRpmbuildScriptIgnoresOtherInstallErrors(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script := storage.object.Spec.Content
	mainCall := strings.LastIndex(script, "\nmain \"$@\"")
	if mainCall < 0 {
		t.Fatal("default script main call not found")
	}
	script = script[:mainCall] + "\ntopdir=$TEST_TOPDIR\nresult_file=$TEST_RESULT_FILE\ndnf_args=()\ncheck_installation\n"
	script = strings.Replace(script, "local install_log=/workspace/install-check.log", "local install_log=$TEST_INSTALL_LOG", 1)

	for _, tc := range []struct {
		name, dnfOutput, wantResult string
	}{
		{"no binary RPM", "", "Succeeded"},
		{"other error", "Error: failed to download repository metadata", "Succeeded"},
		{"missing dependency", "Problem: nothing provides libfoo >= 1 needed by bar-1.x86_64", "InstallFailed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			binDir := filepath.Join(dir, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(binDir, "dnf"), []byte("#!/bin/sh\nprintf '%s\\n' \"$TEST_DNF_OUTPUT\"\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			rpmDir := filepath.Join(dir, "RPMS")
			if err := os.MkdirAll(rpmDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.name != "no binary RPM" {
				if err := os.WriteFile(filepath.Join(rpmDir, "test.rpm"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			resultPath := filepath.Join(dir, "job-result.json")
			cmd := exec.Command("bash")
			cmd.Stdin = strings.NewReader(script)
			cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"), "TEST_TOPDIR="+dir,
				"TEST_RESULT_FILE="+resultPath, "TEST_INSTALL_LOG="+filepath.Join(dir, "install-check.log"),
				"TEST_DNF_OUTPUT="+tc.dnfOutput)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("check installation: %v\n%s", err, output)
			}
			if tc.name == "no binary RPM" {
				if _, err := os.Stat(filepath.Join(dir, "install-check.log")); !os.IsNotExist(err) {
					t.Fatalf("empty binary RPM list must skip dnf: %v", err)
				}
			}
			data, err := os.ReadFile(resultPath)
			if err != nil {
				t.Fatal(err)
			}
			var result ebsv1.JobResult
			if err := json.Unmarshal(data, &result); err != nil {
				t.Fatal(err)
			}
			if string(result.Status) != tc.wantResult {
				t.Fatalf("unexpected result: %s", data)
			}
			if (len(result.MissingDeps) > 0) != (tc.wantResult == "InstallFailed") {
				t.Fatalf("unexpected missing dependencies: %s", data)
			}
		})
	}
}

// Exercise routing, validation, resourceVersion and generation through the real
// ES store. The transport replaces only Elasticsearch.
func TestScriptHTTP(t *testing.T) {
	var document json.RawMessage
	var seq int64
	writes := 0
	client := es.NewClientForTesting("http://es", &http.Client{Transport: confTransport(func(r *http.Request) (*http.Response, error) {
		code := 200
		var body any
		if r.URL.Path == "/ebs-scripts/_pit" || r.URL.Path == "/_pit" || r.URL.Path == "/_search" {
			body = map[string]any{"id": "pit"}
			if r.URL.Path == "/_search" {
				body = map[string]any{"hits": map[string]any{"total": map[string]any{"value": 1}, "hits": []any{map[string]any{"_id": "rpmbuild", "_seq_no": seq, "_primary_term": 1, "_source": document}}}}
			}
			data, _ := json.Marshal(body)
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data))}, nil
		}
		if r.URL.Path != "/ebs-scripts/_doc/rpmbuild" {
			t.Fatalf("unexpected ES path %s", r.URL.Path)
		}
		switch r.Method {
		case "GET":
			if document == nil {
				code = 404
				body = map[string]any{"found": false}
			} else {
				body = map[string]any{"_id": "rpmbuild", "_seq_no": seq, "_primary_term": 1, "_source": document}
			}
		case "PUT":
			if r.URL.Query().Get("op_type") == "create" && document != nil {
				code = 409
				body = map[string]any{"error": "exists"}
				break
			}
			document, _ = io.ReadAll(r.Body)
			writes++
			seq++
			body = map[string]any{"_seq_no": seq, "_primary_term": 1}
		default:
			t.Fatalf("unexpected ES method %s", r.Method)
		}
		data, _ := json.Marshal(body)
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data))}, nil
	})})
	handler, err := configScriptTestHandler(map[string]rest.Storage{"scripts": newScriptStore(client)})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body, content string, want int) *ebsv1.Script {
		t.Helper()
		req := httptest.NewRequest(method, "/apis/ebs/v1"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", content)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, rec.Code, want, rec.Body.String())
		}
		out := new(ebsv1.Script)
		if want < 300 {
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	call("GET", "/scripts/rpmbuild", "", "application/json", 404)
	obj := call("POST", "/scripts", `{"apiVersion":"ebs/v1","kind":"Script","metadata":{"name":"rpmbuild"},"spec":{"content":"#!/bin/sh\necho first\n"}}`, "application/json", 201)
	if obj.ResourceVersion == "" || obj.Generation != 1 || obj.UID == "" {
		t.Fatalf("missing metadata %+v", obj.ObjectMeta)
	}
	original := obj.DeepCopy()
	listResponse := httptest.NewRecorder()
	handler.ServeHTTP(listResponse, httptest.NewRequest("GET", "/apis/ebs/v1/scripts?limit=100", nil))
	var list ebsv1.ScriptList
	if err := json.Unmarshal(listResponse.Body.Bytes(), &list); err != nil || listResponse.Code != 200 || list.Kind != "ScriptList" || len(list.Items) != 1 || list.Items[0].Name != "rpmbuild" {
		t.Fatalf("invalid list: %s, error=%v", listResponse.Body.String(), err)
	}
	call("POST", "/scripts", `{"metadata":{"name":"rpmbuild"},"spec":{"content":"#!/bin/sh\necho first\n"}}`, "application/json", 409)
	call("PUT", "/scripts/rpmbuild", `{"metadata":{"name":"rpmbuild"},"spec":{"content":"#!/bin/sh\necho first\n"}}`, "application/json", 409)
	obj.Spec.Content = "#!/bin/sh\necho updated\n"
	data, _ := json.Marshal(obj)
	obj = call("PUT", "/scripts/rpmbuild", string(data), "application/json", 200)
	if obj.Generation != 2 {
		t.Fatalf("generation=%d", obj.Generation)
	}
	data, _ = json.Marshal(original)
	call("PUT", "/scripts/rpmbuild", string(data), "application/json", 409)
	obj = call("PATCH", "/scripts/rpmbuild", `{"spec":{"content":"#!/bin/sh\necho patched\n"}}`, "application/merge-patch+json", 200)
	if obj.Spec.Content != "#!/bin/sh\necho patched\n" {
		t.Fatal("merge patch not applied")
	}
	call("PATCH", "/scripts/rpmbuild", `[{"op":"replace","path":"/spec/content","value":"#!/bin/bash\necho jsonpatch\n"}]`, "application/json-patch+json", 200)
	call("PATCH", "/scripts/rpmbuild", `{"metadata":{"resourceVersion":"stale"}}`, "application/merge-patch+json", 409)
	call("PATCH", "/scripts/rpmbuild", `{"spec":{"content":"missing shebang"}}`, "application/merge-patch+json", 422)
	call("HEAD", "/scripts/rpmbuild", "", "application/json", 405)
	call("HEAD", "/scripts", "", "application/json", 405)
	call("POST", "/scripts", `{"metadata":{"name":""},"spec":{"content":"#!/bin/sh\n"}}`, "application/json", 422)
	call("POST", "/scripts", `{"metadata":{"name":"INVALID"},"spec":{"content":"#!/bin/sh\n"}}`, "application/json", 422)
	call("PATCH", "/scripts/rpmbuild", `{"metadata":{"name":"other"}}`, "application/merge-patch+json", 400)
	call("PATCH", "/scripts/rpmbuild", `{"spec":{"content":null}}`, "application/merge-patch+json", 422)
	call("GET", "/scripts/rpmbuild/status", "", "application/json", 404)
	call("GET", "/projects/demo/scripts", "", "application/json", 404)
	call("GET", "/scripts?fieldSelector=status.phase=Active", "", "application/json", 400)
	call("POST", "/scripts", `{} {}`, "application/json", 400)
	if writes != 4 {
		t.Fatalf("rejected requests persisted data: writes=%d", writes)
	}
}

func TestScriptDelete(t *testing.T) {
	for _, name := range []string{"custom", "rpmbuild"} {
		t.Run(name, func(t *testing.T) { testScriptDelete(t, name) })
	}
}

func testScriptDelete(t *testing.T, name string) {
	t.Helper()
	var document json.RawMessage
	var seq int64
	deletes := 0
	client := es.NewClientForTesting("http://es", &http.Client{Transport: confTransport(func(r *http.Request) (*http.Response, error) {
		code := 200
		var body any
		if r.URL.Path != "/ebs-scripts/_doc/"+name {
			t.Fatalf("unexpected ES path %s", r.URL.Path)
		}
		switch r.Method {
		case http.MethodGet:
			if document == nil {
				code, body = 404, map[string]any{"found": false}
			} else {
				body = map[string]any{"_id": name, "_seq_no": seq, "_primary_term": 1, "_source": document}
			}
		case http.MethodPut:
			document, _ = io.ReadAll(r.Body)
			seq++
			body = map[string]any{"_seq_no": seq, "_primary_term": 1}
		case http.MethodDelete:
			deletes++
			document = nil
			body = map[string]any{"result": "deleted"}
		default:
			t.Fatalf("unexpected ES method %s", r.Method)
		}
		data, _ := json.Marshal(body)
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data))}, nil
	})})
	handler, err := configScriptTestHandler(map[string]rest.Storage{"scripts": newScriptStore(client)})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, want int) *ebsv1.Script {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/apis/ebs/v1"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, rec.Code, want, rec.Body.String())
		}
		obj := new(ebsv1.Script)
		if want < 300 {
			if err := json.Unmarshal(rec.Body.Bytes(), obj); err != nil {
				t.Fatal(err)
			}
		}
		return obj
	}
	obj := call("POST", "/scripts", `{"metadata":{"name":"`+name+`"},"spec":{"content":"#!/bin/sh\necho custom\n"}}`, 201)
	call("DELETE", "/scripts/"+name, `{"preconditions":{"uid":"wrong","resourceVersion":"`+obj.ResourceVersion+`"}}`, 409)
	call("DELETE", "/scripts/"+name, `{"preconditions":{"uid":"`+string(obj.UID)+`","resourceVersion":"wrong"}}`, 409)
	if deletes != 0 {
		t.Fatalf("failed deletes reached ES: %d", deletes)
	}
	call("DELETE", "/scripts/"+name, `{}`, 200)
	if deletes != 1 || document != nil {
		t.Fatalf("delete not persisted: deletes=%d", deletes)
	}
	call("GET", "/scripts/"+name, "", 404)
}

func TestDefaultRpmbuildScriptSyncsInstalledPackages(t *testing.T) {
	storage := &bootstrapScriptStorage{}
	if err := ensureDefaultScript(context.Background(), storage); err != nil {
		t.Fatal(err)
	}
	script, _, found := strings.Cut(storage.object.Spec.Content, "\nmain \"$@\"")
	if !found {
		t.Fatal("default script main call not found")
	}
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("syncFailure=%t", fail), func(t *testing.T) {
			dir := t.TempDir()
			setup := `
dnf_args=(--disablerepo='*' --enablerepo=ebs-0 --setopt=ebs-0.priority=10)
package_name=example
unuse_gcc_secure=false
preinstall_packages=(extra-tool)
topdir=/workspace/rpmbuild
spec=/workspace/rpmbuild/SPECS/example.spec
dnf() {
  printf '%s\n' "$*" >> "$TEST_DIR/calls"
  if [[ "$*" == *distro-sync* && "$SYNC_FAIL" == true ]]; then return 42; fi
}
install_build_dependencies
`
			cmd := exec.Command("bash")
			cmd.Env = append(os.Environ(), "TEST_DIR="+dir, fmt.Sprintf("SYNC_FAIL=%t", fail))
			cmd.Stdin = strings.NewReader(script + setup)
			output, err := cmd.CombinedOutput()
			if fail {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
					t.Fatalf("sync failure must stop the build: %v\n%s", err, output)
				}
			} else if err != nil {
				t.Fatalf("install dependencies: %v\n%s", err, output)
			}
			prefix := "--disablerepo=* --enablerepo=ebs-0 --setopt=ebs-0.priority=10 -y "
			want := prefix + "distro-sync --allowerasing\n"
			if !fail {
				for _, args := range []string{"install gcc_secure", "install extra-tool", "builddep --define _topdir /workspace/rpmbuild /workspace/rpmbuild/SPECS/example.spec"} {
					want += prefix + args + "\n"
				}
			}
			calls, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil || string(calls) != want {
				t.Fatalf("DNF calls = %q, want %q: %v", calls, want, err)
			}
		})
	}
}
