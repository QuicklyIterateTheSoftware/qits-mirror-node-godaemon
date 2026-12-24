package artifactstore

import (
	"context"
	"errors"
	"os"
	"testing"
)

const id = "0f8fad5b-d9cb-469f-a165-70867728950e"

func TestASweepTakesTheLeftOversOfAKill(t *testing.T) {
	s := newStore(t)
	put(t, s, Registry, jar, "whole", "a/b")
	var left []string
	for _, name := range []string{
		"registry/.top.jar.qits-tmp-" + id,
		"registry/g/a/.a-1.jar.qits-tmp-" + id,
		"registry/g/.hidden/..x.qits-tmp-" + id,
		"mirror/g/.a-1.jar.qits-tmp-" + id,
		".content-types/registry/g/.a-1.jar.qits-tmp-" + id,
		".content-types/mirror/.a-1.jar.qits-tmp-" + id,
		".ready-1234567890123456789.probe",
	} {
		write(t, on(s, name), "half")
		left = append(left, on(s, name))
	}
	swept, err := s.Sweep(t.Context())
	if err != nil || swept != (Swept{Files: 7, Bytes: 28}) {
		t.Error(swept, err)
	}
	for _, name := range left {
		if there(name) {
			t.Error(name)
		}
	}
	if body, contentType, _ := content(t, s, Registry, jar); body != "whole" || contentType != "a/b" {
		t.Error(body, contentType)
	}
	if swept, err := s.Sweep(t.Context()); swept != (Swept{}) || err != nil {
		t.Error("a second sweep: ", swept, err)
	}
}

func TestASweepLeavesEveryOtherName(t *testing.T) {
	s := newStore(t)
	var names []string
	for _, name := range []string{
		"registry/a.jar.qits-tmp-" + id,                                 // not hidden
		"registry/.qits-tmp-" + id,                                      // of no file
		"registry/.a.jar.qits-tmp-",                                     // no id
		"registry/.a.jar.qits-tmp-x",                                    //
		"registry/.a.jar.qits-tmp-" + id + ".jar",                       // goes on
		"registry/.a.jar.qits-tmp-" + id[:35],                           // too short
		"registry/.a.jar.qits-tmp-0F8FAD5B" + id[8:],                    // Java and Go write lower case
		"registry/.a.jar.qits-tmp-0f8fad5b-d9cb-169f-a165-70867728950e", // not a random one
		"registry/.a.jar.tmp-" + id,
		"registry/.ready-1.probe", // only in the root
		".ready-x.probe",
		".a.jar.qits-tmp-" + id, // never in the root
		"other/.a.jar.qits-tmp-" + id,
	} {
		write(t, on(s, name), "x")
		names = append(names, on(s, name))
	}
	directory := on(s, "registry/.d.qits-tmp-"+id)
	write(t, directory+"/x", "x")
	link := on(s, "registry/.l.qits-tmp-"+id)
	if err := os.Symlink("nowhere", link); err != nil {
		t.Fatal(err)
	}
	if swept, err := s.Sweep(t.Context()); swept != (Swept{}) || err != nil {
		t.Error(swept, err)
	}
	for _, name := range append(names, directory+"/x", link) {
		if !there(name) {
			t.Error("deleted: ", name)
		}
	}
}

func TestASweepLeavesThisProcesssOwnDownloads(t *testing.T) {
	s := newStore(t)
	d := create(t, s, Registry, jar, "x")
	if swept, err := s.Sweep(t.Context()); swept != (Swept{}) || err != nil {
		t.Error(swept, err)
	}
	if err := d.Commit(""); err != nil {
		t.Error(err)
	}
}

func TestASweepGoesOnPastWhatItCannotRead(t *testing.T) {
	s := newStore(t)
	closed, stuck := on(s, "registry/a/.x.qits-tmp-"+id), on(s, "registry/b/.x.qits-tmp-"+id)
	free := on(s, "registry/c/.x.qits-tmp-"+id)
	for _, name := range []string{closed, stuck, free} {
		write(t, name, "x")
	}
	readOnly(t, on(s, "registry/b"))
	if err := os.Chmod(on(s, "registry/a"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(on(s, "registry/a"), 0o755) })
	if swept, err := s.Sweep(t.Context()); swept.Files != 1 || !errors.Is(err, os.ErrPermission) || there(free) {
		t.Error(swept, err)
	}
}

func TestASweepStops(t *testing.T) {
	s := newStore(t)
	left := on(s, "registry/.x.qits-tmp-"+id)
	write(t, left, "x")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if swept, err := s.Sweep(ctx); swept.Files != 0 || !errors.Is(err, context.Canceled) || !there(left) {
		t.Error(swept, err)
	}
	if _, err := s.TrimMirror(ctx); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}

func TestPrepareMakesTheDirectoriesAndRefusesAFileInTheirPlace(t *testing.T) {
	root := t.TempDir()
	s := prepared(t, New(root, 0, nil))
	prepared(t, s)
	for _, name := range []string{"registry", "mirror", ".content-types"} {
		if info, err := os.Stat(on(s, name)); err != nil || !info.IsDir() {
			t.Error(name, err)
		}
	}
	other := t.TempDir()
	write(t, other+"/mirror", "x")
	if New(other, 0, nil).Prepare() == nil {
		t.Error("a file was taken for a directory")
	}
}
