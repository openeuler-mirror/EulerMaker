package specparse

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func parseExpandedText(t *testing.T, spec string) *SpecDepend {
	t.Helper()
	depend, err := parseSpec(spec, "demo.spec", "demo-repo", nil)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return depend
}

func TestBasicSpec(t *testing.T) {
	depend := parseExpandedText(t, `
# a comment
Name: demo
Version: 1.2
Release: 3
Epoch: 2
Requires: glibc >= 2.17, make
BuildRequires: gcc
BuildRequires: -junk
Provides: demo-lib = 1.0
`)
	if depend.SpecName != "demo" {
		t.Fatalf("SpecName = %q", depend.SpecName)
	}
	if depend.SpecFileName != "demo.spec" || depend.RepoName != "demo-repo" {
		t.Fatalf("attachment fields: %+v", depend)
	}
	if depend.Version != "2:1.2-3" {
		t.Fatalf("Version = %q, want 2:1.2-3", depend.Version)
	}
	if depend.Release != "3" || depend.Epoch != "2" {
		t.Fatalf("Release/Epoch = %q/%q", depend.Release, depend.Epoch)
	}
	if got := depend.Requires["glibc"]; got.GE != "2.17" {
		t.Fatalf("Requires[glibc] = %+v", got)
	}
	if _, ok := depend.Requires["make"]; !ok {
		t.Fatal("Requires[make] missing")
	}
	if _, ok := depend.BuildRequires["gcc"]; !ok {
		t.Fatal("BuildRequires[gcc] missing")
	}
	if _, ok := depend.BuildRemoves["junk"]; !ok {
		t.Fatal("BuildRemoves[junk] missing")
	}
	if !reflect.DeepEqual(depend.Provides, []string{"demo-lib"}) {
		t.Fatalf("Provides = %v", depend.Provides)
	}
	// No ExclusiveArch declared: platform default set.
	if !reflect.DeepEqual(
		depend.ExclusiveArch,
		[]string{"x86_64", "aarch64", "loongarch64", "riscv64", "ppc64le", "sw_64"},
	) {
		t.Fatalf("ExclusiveArch = %v", depend.ExclusiveArch)
	}
}

func TestVersionJoinZeroEpochAndNoRelease(t *testing.T) {
	depend := parseExpandedText(t, "Name: a\nVersion: 1.0\nEpoch: 0\n")
	if depend.Version != "1.0" {
		t.Fatalf("Version = %q, want 1.0", depend.Version)
	}
}

func TestTagCaseInsensitiveAndLastWins(t *testing.T) {
	depend := parseExpandedText(t, "NAME: first\nname: second\nVERSION : 9.9\n")
	if depend.SpecName != "second" {
		t.Fatalf("SpecName = %q, want second (last wins, case-insensitive)", depend.SpecName)
	}
	if depend.Version != "9.9" {
		t.Fatalf("Version = %q", depend.Version)
	}
}

func TestSingleValueTakesFirstToken(t *testing.T) {
	depend := parseExpandedText(t, "Name: demo extra words\nVersion: 1.0 # trailing\n")
	if depend.SpecName != "demo" || depend.Version != "1.0" {
		t.Fatalf("SpecName/Version = %q/%q", depend.SpecName, depend.Version)
	}
}

func TestMacroExpansion(t *testing.T) {
	depend := parseExpandedText(t, `
%define upstream 1.2
%define releaseBase %{upstream}
Name: demo
Version: %{releaseBase}
Release: %{?with_snapshot}1
Requires: foo >= %{upstream}
Requires: literal %{undefined} bar
`)
	if depend.Version != "1.2-1" {
		t.Fatalf("Version = %q, want 1.2-1 (recursive expansion, conditional without default)", depend.Version)
	}
	if got := depend.Requires["foo"]; got.GE != "1.2" {
		t.Fatalf("Requires[foo] = %+v", got)
	}
	// Undefined plain macro stays literal, then the tokenizer splits on whitespace into separate names.
	for _, key := range []string{"literal", "%{undefined}", "bar"} {
		if _, ok := depend.Requires[key]; !ok {
			t.Fatalf("literal macro key %q missing: %v", key, depend.Requires)
		}
	}
}

func TestExpandedTextUsesBuildPayloadMacros(t *testing.T) {
	depend, err := parseSpec(
		"Name: %{_vendor}openEuler-indexhtml\nVersion: %{version}\n",
		"indexhtml.spec",
		"indexhtml",
		[]string{
			"%_vendor test-",
			"%define version 1.0",
		},
	)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if depend.SpecName != "test-openEuler-indexhtml" || depend.Version != "1.0" {
		t.Fatalf("payload macros not expanded: %+v", depend)
	}
}

func TestSpecMacroOverridesBuildPayloadMacro(t *testing.T) {
	depend, err := parseSpec(
		"%global _vendor spec-\nName: %{_vendor}openEuler-indexhtml\nVersion: 1.0\n",
		"indexhtml.spec",
		"indexhtml",
		[]string{"%_vendor payload-"},
	)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if depend.SpecName != "spec-openEuler-indexhtml" {
		t.Fatalf("spec macro did not override payload: %q", depend.SpecName)
	}
}

func TestConditionalMacros(t *testing.T) {
	depend := parseExpandedText(t, `
%define flag yes
Name: %{?flag:demo}%{!flag:other}
Version: 1.0
Release: %{!flag:neg}2
`)
	if depend.SpecName != "demo" {
		// %{?flag:demo} expands its body, %{!flag:other} is empty.
		t.Fatalf("SpecName = %q, want demo", depend.SpecName)
	}
	if depend.Release != "2" {
		t.Fatalf("Release = %q, want 2", depend.Release)
	}
}

func TestNestedVendorConditional(t *testing.T) {
	const spec = `%global vendor %{?_vendor:%{_vendor}}%{!?_vendor:openEuler}
Name: %{vendor}-indexhtml
Version: 7
`
	for _, tc := range []struct {
		name   string
		macros []string
		want   string
	}{
		{name: "vendor defined", macros: []string{"%_vendor openEuler"}, want: "openEuler-indexhtml"},
		{name: "vendor absent", want: "openEuler-indexhtml"},
		{name: "different vendor", macros: []string{"%_vendor Example"}, want: "Example-indexhtml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			depend, err := parseSpec(spec, "generic-indexhtml.spec", "openEuler-indexhtml", tc.macros)
			if err != nil {
				t.Fatal(err)
			}
			if depend.SpecName != tc.want {
				t.Fatalf("SpecName = %q, want %q", depend.SpecName, tc.want)
			}
		})
	}
}

func TestNegatedConditionalWithoutDefaultFails(t *testing.T) {
	_, err := parseSpec("Name: %{!undefined}\nVersion: 1.0\n", "x.spec", "repo", nil)
	if err == nil {
		t.Fatal("expected parseFailed for %{!undefined} without default")
	}
}

func TestRequirementTwoPhase(t *testing.T) {
	depend := parseExpandedText(t, `
Name: demo
Version: 1.0
Requires: binutils => 2.31
Requires: pinned==1.5
Requires: spaced == 2.0
Requires: (grouped >= 3.0)
Requires: pkg with other
Requires: multi >= 1.0
Requires: multi >= 2.0
`)
	if got := depend.Requires["binutils"]; got.GE != "2.31" {
		t.Fatalf("binutils bare-op backfill: %+v", got)
	}
	if got := depend.Requires["pinned"]; got.EQ != "1.5" || got.GE != "" || got.GT != "" {
		t.Fatalf("pinned == inline whole-key replace: %+v", got)
	}
	if got := depend.Requires["spaced"]; got.EQ != "2.0" {
		t.Fatalf("spaced == inline replace must trim blanks: %+v", got)
	}
	if _, ok := depend.Requires["spaced "]; ok {
		t.Fatal("spaced == must not register a blank-padded phantom key")
	}
	if got := depend.Requires["grouped"]; got.GE != "3.0" {
		t.Fatalf("paren strip: %+v", got)
	}
	if _, ok := depend.Requires["with"]; ok {
		t.Fatal("with must be skipped")
	}
	if got := depend.Requires["multi"]; got.GE != "2.0" {
		t.Fatalf("same name+op last wins: %+v", got)
	}
}

func TestDanglingOperatorDoesNotLeakToNextLine(t *testing.T) {
	// A line-trailing bare operator (macro expansion can legitimately empty
	// the version, e.g. "glibc => %{?ver}") must be discarded at end of line:
	// the dependency keeps its bare constraint and the next line's first token is never consumed as its version.
	depend := parseExpandedText(t, `
Name: demo
Version: 1.0
Requires: glibc =>
Requires: openssl
`)
	if got := depend.Requires["glibc"]; got.GE != "" {
		t.Fatalf("dangling operator must be discarded, glibc: %+v", got)
	}
	if _, ok := depend.Requires["openssl"]; !ok {
		t.Fatal("next line's first token must not be consumed as a version")
	}
	if got := depend.Requires["openssl"]; got.GE != "" {
		t.Fatalf("openssl must stay bare: %+v", got)
	}
}

func TestOperatorWithoutPrecedingTokenFails(t *testing.T) {
	_, err := parseSpec("Name: demo\nVersion: 1.0\nRequires: >= 1.0\n", "x.spec", "repo", nil)
	if err == nil {
		t.Fatal("expected parseFailed for leading operator token")
	}
}

func TestSubpackageOnlyMergesBuildRequires(t *testing.T) {
	depend := parseExpandedText(t, `
Name: demo
Version: 1.0
Requires: maindep
BuildRequires: common >= 1
%description
BuildRequires: not-metadata
%package devel
Requires: subdep
BuildRequires: subbuild, common < 3
ExclusiveArch: x86_64
ExcludeArch: aarch64
Version: 9.9
Release: 9%{?dist}
Epoch: 5
Name: subname
%description devel
BuildRequires: not-a-dependency
%package -n custom-name
Provides: subprov
buildrequires: java-devel, -disabled
%prep
BuildRequires: shell-text
%changelog
BuildRequires: old-dependency
Requires: afterlog
`)
	if _, ok := depend.Requires["maindep"]; !ok {
		t.Fatal("maindep missing")
	}
	if _, ok := depend.Requires["subdep"]; ok || len(depend.Provides) != 0 ||
		!reflect.DeepEqual(depend.ExclusiveArch, defaultExclusiveArch[:]) {
		t.Fatalf("subpackage metadata leaked into main package: %+v", depend)
	}
	common := depend.BuildRequires["common"]
	_, sub := depend.BuildRequires["subbuild"]
	_, java := depend.BuildRequires["java-devel"]
	_, removed := depend.BuildRemoves["disabled"]
	if len(depend.BuildRequires) != 3 || common.GE != "1" || common.LT != "3" || !sub || !java || !removed {
		t.Fatalf("build requirements = %v, removals = %v", depend.BuildRequires, depend.BuildRemoves)
	}
	if depend.SpecName != "demo" {
		t.Fatalf("subpackage Name must not override: SpecName = %q", depend.SpecName)
	}
	if depend.Version != "1.0" {
		t.Fatalf("subpackage Version must not override: Version = %q", depend.Version)
	}
	if depend.Release != "" {
		t.Fatalf("subpackage Release must not merge: Release = %q", depend.Release)
	}
	if depend.Epoch != "" {
		t.Fatalf("subpackage Epoch must not merge: Epoch = %q", depend.Epoch)
	}
	if _, ok := depend.Requires["afterlog"]; !ok {
		t.Fatal("changelog must reset subpackage context")
	}
}

func TestDescriptionMultilineTermination(t *testing.T) {
	depend := parseExpandedText(t, `
Name: demo
%description
Some free text with Name: not-a-tag-inside
still body
Version: 1.0
`)
	// The free-text lines hit nothing and accumulate; Version must still parse.
	if depend.Version != "1.0" {
		t.Fatalf("Version = %q (multiline termination broken)", depend.Version)
	}
}

func TestExclusiveArchNormalize(t *testing.T) {
	depend := parseExpandedText(t, "Name: a\nVersion: 1.0\nExclusiveArch: x86 aarch64\nExcludeArch: aarch64\n")
	want := []string{"x86", "x86_64"}
	if !reflect.DeepEqual(depend.ExclusiveArch, want) {
		t.Fatalf("ExclusiveArch = %v, want %v (x86 normalized, aarch64 excluded)", depend.ExclusiveArch, want)
	}
}

func TestExclusiveArchFullyExcludedFails(t *testing.T) {
	// A whitelist fully excluded by excludeArch means no buildable architecture, and an empty list would invert
	// archSupported's empty=allow-all semantics — parseFailed instead.
	_, err := parseSpec("Name: demo\nVersion: 1.0\nExclusiveArch: x86_64\nExcludeArch: x86\n", "x.spec", "repo", nil)
	if err == nil || !strings.Contains(err.Error(), "exclusiveArch") {
		t.Fatalf("error = %v, want a parseFailed mentioning exclusiveArch", err)
	}
}

func TestMacroLineFallbackDiscarded(t *testing.T) {
	depend := parseExpandedText(t, `
Name: demo
%prep
%setup -q
Version: 1.0
%Package devel
plain text line
Release: 2
`)
	if depend.Version != "1.0-2" || depend.Release != "2" {
		t.Fatalf("Version/Release = %q/%q", depend.Version, depend.Release)
	}
}

func TestMissingNameOrVersionFails(t *testing.T) {
	if _, err := parseSpec("Version: 1.0\n", "x.spec", "repo", nil); err == nil {
		t.Fatal("missing Name must fail")
	}
	if _, err := parseSpec("Name: demo\n", "x.spec", "repo", nil); err == nil {
		t.Fatal("missing Version must fail")
	}
}

// stubRpmspec installs a fake rpmspec executable that records its argv.
func stubRpmspec(t *testing.T, stdout string) (argvFile *string) {
	t.Helper()
	dir := t.TempDir()
	argvPath := filepath.Join(dir, "argv")
	script := filepath.Join(dir, "rpmspec-stub")
	content := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argvPath + "\nprintf '%s' " + shellQuote(stdout) + "\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	old := rpmspecCommand
	rpmspecCommand = script
	t.Cleanup(func() { rpmspecCommand = old })
	return &argvPath
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func TestRpmspecOutputUsed(t *testing.T) {
	// The stub echoes back an expanded spec with macros already resolved.
	argvFile := stubRpmspec(t, "Name: expanded\nVersion: 9.9\n")
	depend, err := Parse(
		"Name: %{would_not_expand}\nVersion: 0.1\n",
		"x.spec",
		"repo",
		"aarch64",
		[]string{"%define foo bar"},
	)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if depend.SpecName != "expanded" || depend.Version != "9.9" || depend.ParseWarning != "" {
		t.Fatalf("primary path not used: %+v", depend)
	}
	argv, err := os.ReadFile(*argvFile)
	if err != nil {
		t.Fatal(err)
	}
	joined := string(argv)
	if !strings.Contains(joined, "--target=aarch64") || !strings.Contains(joined, "-P") ||
		!strings.Contains(joined, "--load=") {
		t.Fatalf("rpmspec argv = %q", joined)
	}
}

func TestRpmspecPythonABI(t *testing.T) {
	if _, err := exec.LookPath("rpmspec"); err != nil {
		t.Skip("requires rpmspec; run in the Controller Manager runtime image")
	}
	const versionCode = `import sys; print('%d.%d' % sys.version_info[:2])`
	version, err := exec.Command("/usr/bin/python3", "-c", versionCode).Output()
	if os.IsNotExist(err) {
		t.Skip("requires Python 3; run in the Controller Manager runtime image")
	}
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(string(version))
	for _, test := range []struct {
		name        string
		interpreter string
		expression  string
	}{
		{
			name:        "unversioned command",
			interpreter: "/usr/bin/python",
			expression:  `%(/usr/bin/python -c "import sys; print('.'.join(map(str, sys.version_info[:2])))")`,
		},
		{
			name:        "python macro",
			interpreter: "/usr/bin/python",
			expression:  `%(%{__python} -c "import sys; print('.'.join(map(str, sys.version_info[:2])))")`,
		},
		{
			name:        "python3 macro",
			interpreter: "/usr/bin/python3",
			expression:  `%(%{__python3} -c "import sys; print('.'.join(map(str, sys.version_info[:2])))")`,
		},
		{
			name:        "python3 version macro",
			interpreter: "/usr/bin/python3",
			expression:  `%{python3_version}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := os.Stat(test.interpreter); os.IsNotExist(err) {
				t.Skip("requires " + test.interpreter + "; run in the Controller Manager runtime image")
			}
			spec := "Name: python-abi-test\nVersion: 1\nRelease: 1\nSummary: Python ABI expansion\nLicense: MIT\n" +
				"Requires: python(abi) = " + test.expression + "\n%description\nPython ABI expansion.\n"
			depend, err := Parse(spec, "python-abi-test.spec", "python-abi-test", "x86_64", nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := depend.Requires["python(abi)"].EQ; got != want {
				t.Fatalf("python(abi) = %q, want %q", got, want)
			}
		})
	}
}

func TestRpmspecEmptyOutputFails(t *testing.T) {
	stubRpmspec(t, "")
	if _, err := Parse("Name: raw\nVersion: 1.0\n", "x.spec", "repo", "x86_64", nil); err == nil ||
		!strings.Contains(err.Error(), "empty output") {
		t.Fatalf("expected empty output error, got %v", err)
	}
}

func TestRpmspecMissingFails(t *testing.T) {
	old := rpmspecCommand
	rpmspecCommand = filepath.Join(t.TempDir(), "missing-rpmspec")
	t.Cleanup(func() { rpmspecCommand = old })
	if _, err := Parse("Name: raw\nVersion: 1.0\n", "x.spec", "repo", "x86_64", nil); err == nil {
		t.Fatal("missing rpmspec must not fall back to raw spec")
	}
}

func TestRpmspecExitFailureDoesNotUseStdout(t *testing.T) {
	old := rpmspecCommand
	script := filepath.Join(t.TempDir(), "rpmspec-stub")
	stub := "#!/bin/sh\nprintf 'Name: expanded\\nVersion: 9.9\\n'\necho failed >&2\nexit 1\n"
	if err := os.WriteFile(script, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	rpmspecCommand = script
	t.Cleanup(func() { rpmspecCommand = old })
	depend, err := Parse("Name: raw\nVersion: 1.0\n", "x.spec", "repo", "x86_64", nil)
	if err != nil || depend.SpecName != "raw" || depend.Version != "1.0" || !strings.Contains(depend.ParseWarning, "failed") {
		t.Fatalf("raw fallback: depend=%+v err=%v", depend, err)
	}
}

func TestRawSpecFallback(t *testing.T) {
	old := rpmspecCommand
	script := filepath.Join(t.TempDir(), "rpmspec-stub")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"Unknown option v in pytest()\" >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rpmspecCommand = script
	t.Cleanup(func() { rpmspecCommand = old })
	base := "%global srcname systemd\nName: python-%{srcname}\nVersion: 1\nRelease: 2%{?dist}\nBuildRequires: gcc\nExclusiveArch: aarch64\n"
	for _, tail := range []string{
		"%description\ndescription\n%check\n%pytest -v\nName: shell-text\nVersion: 99\nBuildRequires: not-a-dependency\n",
		"%python_extras_subpkg -n python3-bleach -i /unused css\n%description\nbleach\n",
		"%package devel\nRequires: %{unknown_subpackage_macro}\n%description devel\nsubpackage\n",
	} {
		depend, err := Parse(base+tail, "python.spec", "python", "aarch64", []string{"%dist .test"})
		if err != nil {
			t.Fatal(err)
		}
		if depend.SpecName != "python-systemd" || depend.Version != "1-2.test" || len(depend.BuildRequires) != 1 ||
			!reflect.DeepEqual(depend.ExclusiveArch, []string{"aarch64"}) || !strings.HasPrefix(depend.ParseWarning, RawFallbackWarning) {
			t.Fatalf("fallback metadata: %+v", depend)
		}
		if _, ok := depend.BuildRequires["gcc"]; !ok {
			t.Fatal("build dependency lost")
		}
	}
	for name, spec := range map[string]string{
		"missing name":             "Version: 1\n",
		"missing version":          "Name: demo\n",
		"unresolved name":          "Name: %{unknown}\nVersion: 1\n",
		"unresolved dependency":    base + "BuildRequires: %{unknown}\n",
		"unresolved subdep":        base + "%package tools\nBuildRequires: %{unknown}\n",
		"unresolved architecture":  base + "ExclusiveArch: %arm64\n",
		"executable version":       "Name: demo\nVersion: %(echo 1)\n",
		"unfinished continuation":  base + "BuildRequires: gcc \\",
		"empty continuation":       base + "BuildRequires: gcc \\\n",
		"comment continuation":     base + "BuildRequires: gcc \\\n# ambiguous dependency\n",
		"section continuation":     base + "BuildRequires: gcc \\\n%description\ntext\n",
		"conditional continuation": base + "BuildRequires: gcc \\\n%ifarch aarch64\nmake\n%endif\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(spec, "demo.spec", "demo", "aarch64", nil); err == nil ||
				!strings.Contains(err.Error(), "Unknown option v") || !strings.Contains(err.Error(), "raw spec fallback failed") {
				t.Fatalf("must retain both diagnostics: %v", err)
			}
		})
	}
}

func TestRawSpecFallbackConditionals(t *testing.T) {
	old := rpmspecCommand
	script := filepath.Join(t.TempDir(), "rpmspec-stub")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'Unknown tag: %python_extras_subpkg' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rpmspecCommand = script
	t.Cleanup(func() { rpmspecCommand = old })
	const base = "Name: python-requests\nVersion: 1\n%python_extras_subpkg -n python3-requests -i /unused socks\n"
	for _, directive := range []string{"%if 0", "%ifarch aarch64", "%ifnarch aarch64", "%ifos linux", "%ifnos linux"} {
		t.Run(directive, func(t *testing.T) {
			spec := base + directive + `
BuildRequires: first
ExclusiveArch: aarch64
%if 0
BuildRequires: nested
%else
BuildRequires: nested-alternative
%endif
%elif 1
BuildRequires: second
%elifarch x86_64
BuildRequires: third
%elifnarch aarch64
BuildRequires: fourth
%elifos linux
BuildRequires: fifth
%elifnos linux
BuildRequires: sixth
%else
BuildRequires: last
ExclusiveArch: x86_64
Version: 2
%endif
%description
BuildRequires: not-metadata
`
			depend, err := Parse(spec, "python-requests.spec", "python-requests", "aarch64", nil)
			if err != nil {
				t.Fatal(err)
			}
			if depend.SpecName != "python-requests" || depend.Version != "2" || len(depend.BuildRequires) != 9 ||
				!reflect.DeepEqual(depend.ExclusiveArch, []string{"x86_64", "aarch64"}) ||
				!strings.HasPrefix(depend.ParseWarning, RawFallbackWarning) || !strings.Contains(depend.ParseWarning, "Unknown tag") {
				t.Fatalf("conditional fallback metadata: %+v", depend)
			}
			for _, name := range []string{"first", "nested", "nested-alternative", "second", "third", "fourth", "fifth", "sixth", "last"} {
				if _, ok := depend.BuildRequires[name]; !ok {
					t.Errorf("missing dependency from raw branch: %s", name)
				}
			}
		})
	}
	t.Run("condition is not executed", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "executed")
		spec := base + "%if %(touch " + marker + ")\nBuildRequires: gcc\n%endif\n"
		if _, err := Parse(spec, "python-requests.spec", "python-requests", "aarch64", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("raw fallback must not execute conditions: %v", err)
		}
	})
}

func TestRawSpecFallbackHeaderContinuations(t *testing.T) {
	old := rpmspecCommand
	script := filepath.Join(t.TempDir(), "rpmspec-stub")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"Unknown option W in pytest()\" >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rpmspecCommand = script
	t.Cleanup(func() { rpmspecCommand = old })
	const spec = `%global _description \
Python driver for MongoDB. \
This description does not declare dependencies.
%global build_deps gcc, \
    make >= 4
Name: python-pymongo
Version: 1
BuildRequires: %{build_deps}, \
    python3-devel
Requires: python3, \
    glibc
ExclusiveArch: aarch64 \
    x86_64
%description
%{_description}
BuildRequires: ignored-in-description
%package tools
BuildRequires: java-devel, \
    javapackages-tools
%description tools
BuildRequires: ignored-in-subpackage-description
%package -n custom-name
BuildRequires: libfoo-devel >= 2
%check
%pytest -W error
BuildRequires: must-not-be-collected
`
	for _, newline := range []string{"\n", "\r\n"} {
		depend, err := Parse(strings.ReplaceAll(spec, "\n", newline), "python-pymongo.spec", "python-pymongo", "aarch64", nil)
		if err != nil {
			t.Fatal(err)
		}
		if depend.SpecName != "python-pymongo" || !strings.Contains(depend.ParseWarning, "Unknown option W") ||
			len(depend.BuildRequires) != 6 || len(depend.Requires) != 2 {
			t.Fatalf("continued header metadata: %+v", depend)
		}
		for _, name := range []string{"gcc", "make", "python3-devel", "java-devel", "javapackages-tools", "libfoo-devel"} {
			if _, ok := depend.BuildRequires[name]; !ok {
				t.Fatalf("missing continued dependency %s: %+v", name, depend.BuildRequires)
			}
		}
		if depend.BuildRequires["make"].GE != "4" || depend.BuildRequires["libfoo-devel"].GE != "2" ||
			!reflect.DeepEqual(depend.ExclusiveArch, []string{"aarch64", "x86_64"}) {
			t.Fatalf("continued constraints lost: %+v", depend)
		}
	}
}

func TestRpmspecStopsWithReconcileContext(t *testing.T) {
	old := rpmspecCommand
	rpmspecCommand = filepath.Join(t.TempDir(), "rpmspec")
	t.Cleanup(func() { rpmspecCommand = old })
	if err := os.WriteFile(rpmspecCommand, []byte("#!/bin/sh\nexec sleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	timer := time.AfterFunc(50*time.Millisecond, cancel)
	defer timer.Stop()
	result, err := ParseWithSources(ctx, "Name: demo\nVersion: 1\n", "demo.spec", "demo", "aarch64", nil, nil)
	if result != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation without fallback: result=%v err=%v", result, err)
	}
}

func TestRpmspecTimeoutDoesNotFallback(t *testing.T) {
	oldCommand, oldTimeout := rpmspecCommand, rpmspecTimeout
	script := filepath.Join(t.TempDir(), "rpmspec-stub")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rpmspecCommand, rpmspecTimeout = script, 20*time.Millisecond
	t.Cleanup(func() { rpmspecCommand, rpmspecTimeout = oldCommand, oldTimeout })
	if _, err := Parse("Name: raw\nVersion: 1\n", "demo.spec", "demo", "aarch64", nil); err == nil ||
		!strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("timeout must fail: %v", err)
	}
}

func TestParseFetchesMissingSourceAndRetries(t *testing.T) {
	old := rpmspecCommand
	script := filepath.Join(t.TempDir(), "rpmspec-stub")
	stub := `#!/bin/sh
for arg in "$@"; do
  case "$arg" in "_sourcedir "*) source_dir=${arg#_sourcedir };; esac
done
if [ ! -f "$source_dir/LanguageList" ]; then
  echo "cannot open file '$source_dir/LanguageList' (No such file or directory)" >&2
  exit 1
fi
printf 'Name: demo\nVersion: 1\n'
`
	if err := os.WriteFile(script, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	rpmspecCommand = script
	t.Cleanup(func() { rpmspecCommand = old })
	calls := 0
	result, err := ParseWithSources(
		t.Context(),
		"Name: demo\nVersion: 1\n",
		"demo.spec",
		"demo",
		"x86_64",
		nil,
		func(name string) (string, error) {
			calls++
			if name != "LanguageList" {
				t.Fatalf("unexpected source %q", name)
			}
			return "en_US", nil
		},
	)
	if err != nil || result.SpecName != "demo" || calls != 1 {
		t.Fatalf("result=%+v err=%v calls=%d", result, err, calls)
	}
}

func TestExplicitlyReadSources(t *testing.T) {
	spec := `Name: lodash
Source0: lodash.tar.gz
Source4: macros.ruby
Source5: %{name}-modules.txt
Source6: ../outside.txt
Source7: %{dynamic}-modules.txt
Source8: commented.txt
%{load:%{SOURCE4}}
# %{load:%{SOURCE8}}
%{lua:
for line in io.open(rpm.expand("%SOURCE5")):lines() do
end}
%{lua: io.open(rpm.expand("%SOURCE6")) }
%{lua: io.open(rpm.expand("%SOURCE7")) }
`
	names, err := explicitlyReadSources(spec)
	if err != nil || !reflect.DeepEqual(names, []string{"lodash-modules.txt", "macros.ruby"}) {
		t.Fatalf("explicit sources = %v, err = %v", names, err)
	}
}

func TestExplicitSourcesRespectFileLimit(t *testing.T) {
	spec := `Name: demo
Source1: one.txt
Source2: two.txt
Source3: three.txt
Source4: four.txt
%{load:%{SOURCE1}}
%{load:%{SOURCE2}}
%{load:%{SOURCE3}}
%{load:%{SOURCE4}}
`
	if _, err := explicitlyReadSources(spec); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("expected source count limit, got %v", err)
	}
}

func TestParsePrefetchesExplicitSources(t *testing.T) {
	old := rpmspecCommand
	script := filepath.Join(t.TempDir(), "rpmspec-stub")
	stub := `#!/bin/sh
for arg in "$@"; do
  case "$arg" in "_sourcedir "*) source_dir=${arg#_sourcedir };; esac
done
if [ ! -f "$source_dir/macros.ruby" ] || [ ! -f "$source_dir/lodash-modules.txt" ]; then
  echo 'missing explicit source' >&2
  exit 1
fi
printf 'Name: demo\nVersion: 1\n'
`
	if err := os.WriteFile(script, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	rpmspecCommand = script
	t.Cleanup(func() { rpmspecCommand = old })
	spec := "Name: lodash\nSource0: source.tar.gz\nSource4: macros.ruby\n" +
		"Source5: %{name}-modules.txt\n%{load:%{SOURCE4}}\n" +
		"%{lua: io.open(rpm.expand(\"%SOURCE5\"))}\n"
	var fetched []string
	result, err := ParseWithSources(t.Context(), spec, "lodash.spec", "lodash", "x86_64", nil, func(name string) (string, error) {
		fetched = append(fetched, name)
		return "text", nil
	})
	if err != nil || result.SpecName != "demo" ||
		!reflect.DeepEqual(fetched, []string{"lodash-modules.txt", "macros.ruby"}) {
		t.Fatalf("result = %+v, err = %v, fetched = %v", result, err, fetched)
	}
}

func TestExplicitSourceFetchFailureIsClassified(t *testing.T) {
	stubRpmspec(t, "Name: demo\nVersion: 1\n")
	spec := "Name: demo\nSource4: macros.ruby\n%{load:%{SOURCE4}}\n"
	want := errors.New("git temporarily unavailable")
	_, err := ParseWithSources(
		t.Context(),
		spec,
		"demo.spec",
		"demo",
		"x86_64",
		nil,
		func(string) (string, error) { return "", want },
	)
	var fetchErr *SourceFetchError
	if !errors.As(err, &fetchErr) || !errors.Is(err, want) || fetchErr.Name != "macros.ruby" {
		t.Fatalf("expected typed source fetch failure, got %v", err)
	}
}

func TestParseDoesNotFetchOutsideIsolatedSources(t *testing.T) {
	old := rpmspecCommand
	script := filepath.Join(t.TempDir(), "rpmspec-stub")
	stub := "#!/bin/sh\necho 'cannot open file /etc/passwd (No such file or directory)' >&2\nexit 1\n"
	if err := os.WriteFile(script, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	rpmspecCommand = script
	t.Cleanup(func() { rpmspecCommand = old })
	depend, err := ParseWithSources(
		t.Context(),
		"Name: demo\nVersion: 1\n",
		"demo.spec",
		"demo",
		"x86_64",
		nil,
		func(name string) (string, error) {
			t.Fatalf("unexpected fetch %q", name)
			return "", nil
		},
	)
	if err != nil || depend.ParseWarning == "" {
		t.Fatalf("expected raw fallback without fetching external paths: depend=%+v err=%v", depend, err)
	}
}

func TestParseSourceFetchErrorIsTyped(t *testing.T) {
	old := rpmspecCommand
	script := filepath.Join(t.TempDir(), "rpmspec-stub")
	stub := `#!/bin/sh
for arg in "$@"; do
  case "$arg" in "_sourcedir "*) source_dir=${arg#_sourcedir };; esac
done
echo "Unable to open $source_dir/grub.macros: No such file or directory" >&2
exit 1
`
	if err := os.WriteFile(script, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	rpmspecCommand = script
	t.Cleanup(func() { rpmspecCommand = old })
	want := fmt.Errorf("git unavailable")
	_, err := ParseWithSources(
		t.Context(),
		"Name: demo\nVersion: 1\n",
		"demo.spec",
		"demo",
		"x86_64",
		nil,
		func(name string) (string, error) {
			if name != "grub.macros" {
				t.Fatalf("unexpected source %q", name)
			}
			return "", want
		},
	)
	var fetchErr *SourceFetchError
	if !errors.As(err, &fetchErr) || !errors.Is(err, want) {
		t.Fatalf("expected wrapped source fetch error, got %v", err)
	}
}

func TestParseFailedDoesNotBlockSiblings(t *testing.T) {
	specs := map[string]string{
		"good.spec": "Name: good\nVersion: 1.0\n",
		"bad.spec":  "Version: 1.0\n",
	}
	var succeeded []string
	for name, text := range specs {
		if depend, err := parseSpec(text, name, "repo", nil); err == nil {
			succeeded = append(succeeded, depend.SpecName)
		}
	}
	if !reflect.DeepEqual(succeeded, []string{"good"}) {
		t.Fatalf("succeeded = %v", succeeded)
	}
}

// Mutually referencing macros never reach a fixed point and self-referencing macros grow without bound; both must fail
// the spec quickly (bounded by maxExpandRounds / maxExpandLength) instead of hanging or exhausting memory.
func TestMacroExpansionBounded(t *testing.T) {
	cases := []struct {
		name string
		spec string
	}{
		{"mutual reference", "%define x %{y}\n%define y %{x}\nName: %{x}\nVersion: 1.0\n"},
		{"self reference linear", "%define x %{x}a\nName: %{x}\nVersion: 1.0\n"},
		{"self reference exponential", "%define x %{x}%{x}\nName: %{x}\nVersion: 1.0\n"},
	}
	for _, tc := range cases {
		if _, err := parseSpec(tc.spec, "x.spec", "repo", nil); err == nil {
			t.Fatalf("%s: expected bounded-expansion failure, got success", tc.name)
		}
	}
}

func TestMissingSourceName(t *testing.T) {
	const dir = "/tmp/specparse-test/SOURCES"
	for _, tc := range []struct{ message, want string }{
		{`error: lua script failed: [string "<lua>"]:766: Unable to open ` + dir + `/google-noto-sans-sinhala-ex.conf`, "google-noto-sans-sinhala-ex.conf"},
		{`Unable to open '` + dir + `/fonts.conf'`, "fonts.conf"},
		{`cannot open file '` + dir + `/fonts.conf' (No such file or directory)`, "fonts.conf"},
		{`Unable to open /etc/fonts.conf`, ""},
		{`Unable to open ` + dir + `/../fonts.conf`, ""},
		{`Unable to open ` + dir + `/nested/fonts.conf`, ""},
		{`Unable to open ` + dir + `-other/fonts.conf`, ""},
		{`syntax error in ` + dir + `/fonts.conf`, ""},
	} {
		t.Run(tc.message, func(t *testing.T) {
			if got := missingSourceName(tc.message, dir); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseUnableToOpenSource(t *testing.T) {
	for _, mode := range []string{"success", "missing", "still-fails", "limit"} {
		t.Run(mode, func(t *testing.T) {
			old := rpmspecCommand
			script := filepath.Join(t.TempDir(), "rpmspec-stub")
			stub := `#!/bin/sh
for arg in "$@"; do
  case "$arg" in "_sourcedir "*) source_dir=${arg#_sourcedir };; esac
done
for name in google-noto-sans-sinhala-ex.conf second.conf third.conf fourth.conf; do
  if [ ! -f "$source_dir/$name" ] || [ "$TEST_SOURCE_MODE" = still-fails ]; then
    echo "error: lua script failed: [string \"<lua>\"]:766: Unable to open $source_dir/$name" >&2
    exit 1
  fi
  [ "$TEST_SOURCE_MODE" = limit ] || break
done
printf 'Name: expanded\nVersion: 1\n'
`
			if err := os.WriteFile(script, []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			rpmspecCommand = script
			t.Cleanup(func() { rpmspecCommand = old })
			t.Setenv("TEST_SOURCE_MODE", mode)
			calls := 0
			result, err := ParseWithSources(t.Context(), "Name: raw\nVersion: 1\n", "fonts.spec", "fonts", "x86_64", nil,
				func(name string) (string, error) {
					calls++
					if mode == "missing" {
						return "", os.ErrNotExist
					}
					return "font configuration", nil
				})
			if mode == "success" {
				if err != nil || result == nil || result.SpecName != "expanded" {
					t.Fatalf("result=%+v err=%v", result, err)
				}
			} else if err == nil || result != nil || !strings.Contains(err.Error(), "Unable to open") {
				t.Fatalf("must fail without raw spec fallback: result=%+v err=%v", result, err)
			}
			wantCalls := 1
			if mode == "limit" {
				wantCalls = maxSourceFiles
			}
			if calls != wantCalls {
				t.Fatalf("fetch calls=%d, want %d", calls, wantCalls)
			}
		})
	}
}
