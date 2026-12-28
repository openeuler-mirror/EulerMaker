package syncer

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	ebsv1 "ebs-api/ebs/v1"
)

func manifest(names ...string) Manifest {
	data := "packages:\n"
	for _, name := range names {
		data += "  - name: " + name + "\n"
	}
	return Manifest{Path: "baseos/packages.yaml", Data: []byte(data)}
}

func TestBuildList(t *testing.T) {
	files := []Manifest{manifest("gcc", "zlib"), manifest("zlib", "ant")}
	list, err := buildList(files, "refs/heads/default")
	if err != nil {
		t.Fatal(err)
	}
	expected := []ebsv1.PackageRepo{{Name: "ant"}, {Name: "gcc"}, {Name: "zlib"}}
	if !reflect.DeepEqual(list, expected) {
		t.Fatal(list)
	}
	reversed, err := buildList([]Manifest{files[1], files[0]}, "refs/heads/default")
	if err != nil || digest(list) != digest(reversed) {
		t.Fatal("unstable digest", err)
	}
	files[1].PackageRef = "refs/heads/other"
	if _, err := buildList(files, "refs/heads/default"); err == nil {
		t.Fatal("conflicting ref accepted")
	}
}

func TestBuildListReferences(t *testing.T) {
	f := manifest("gcc")
	if _, err := buildList([]Manifest{f}, ""); err == nil {
		t.Fatal("missing default reference accepted")
	}
	f.PackageRef = "refs/tags/release"
	list, err := buildList([]Manifest{f}, "")
	if err != nil || list[0].Ref != f.PackageRef {
		t.Fatal(list, err)
	}
	f.PackageRef = "bad ref"
	if _, err := buildList([]Manifest{f}, "refs/heads/default"); err == nil {
		t.Fatal("invalid explicit reference accepted")
	}
}

func TestDifferenceIncludesManualOverrides(t *testing.T) {
	list, err := buildList([]Manifest{manifest("zlib", "ant", "gcc", "make")}, "refs/heads/default")
	if err != nil {
		t.Fatal(err)
	}
	old := []ebsv1.PackageRepo{
		{Name: "gcc", URL: "https://custom.example.com/gcc.git", Ref: "refs/heads/custom", CommitID: strings.Repeat("a", 40)},
		{Name: "make"},
		{Name: "manual", URL: "https://custom.example.com/manual.git"},
	}
	d := difference(old, list)
	if d.Modified != 1 || d.Removed != 1 || d.Added != 2 || len(d.Changes) != 4 {
		t.Fatal(d)
	}
	expected := []Change{
		{Name: "ant", After: &list[0]},
		{Name: "gcc", Before: &old[0], After: &list[1]},
		{Name: "manual", Before: &old[2]},
		{Name: "zlib", After: &list[3]},
	}
	if !reflect.DeepEqual(d.Changes, expected) {
		t.Fatal("unexpected change order or contents", d.Changes)
	}
}

func TestMalformedManifest(t *testing.T) {
	for _, data := range []string{"packages: [gcc]", "packages: [{name: 42}]", "packages: [{name: '../bad'}]", "packages: {}", "packages: [{name: gcc, name: other}]"} {
		if _, err := buildList([]Manifest{{Path: "test.yaml", Data: []byte(data)}}, "refs/heads/main"); err == nil {
			t.Fatal("accepted", data)
		}
	}
}

func TestBuildListLargePackageSet(t *testing.T) {
	const count = 10001
	var data strings.Builder
	data.WriteString("packages:\n")
	for i := 0; i < count; i++ {
		fmt.Fprintf(&data, "  - name: package-%05d\n", i)
	}
	files := []Manifest{{Path: "packages.yaml", Data: []byte(data.String())}}
	list, err := buildList(files, "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != count {
		t.Fatalf("package count = %d, want %d", len(list), count)
	}
}
