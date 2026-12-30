package app

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/settings"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

// javaVolume is the three volumes as the Java daemon left them when it was killed,
// and answers.json, what it had answered from them. TestMakeTheJavaVolume makes it.
const javaVolume = "testdata/java-volume.tar.gz"

const (
	tgz     = "/artifacts/npm/npmjs/@s/demo/-/demo-1.0.0.tgz"
	stamped = "/artifacts/maven/maven/org/example/demo/2.0-SNAPSHOT/demo-2.0-20260101.010101-1.jar"
	lateJar = "/artifacts/maven/maven/org/example/late/1.0/late-1.0.jar"
)

// leftOver are the names that only a killed daemon leaves.
var leftOver = regexp.MustCompile(`/\.late\.git\.clone(/|$)|\.qits-tmp-|\.fill$`)

// answered is one of the daemon's, without the headers that differ from run to run.
type answered struct {
	Status int
	Header map[string]string
	Body   string
}

func answerOf(t *testing.T, address, path string) answered {
	t.Helper()
	resp, err := http.Get("http://" + address + path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	a := answered{resp.StatusCode, map[string]string{}, string(body)}
	for name, values := range resp.Header {
		if name != "Date" {
			a.Header[name] = strings.Join(values, ", ")
		}
	}
	return a
}

// recorded are the requests of answers.json: whatever is answered from the disk.
func (w *world) recorded(main, images string) map[string]answered {
	all := map[string]answered{}
	for _, path := range []string{jar, pom, tgz, stamped} {
		all[path] = answerOf(w.T, main, "/artifacts/registry"+path)
	}
	for _, path := range []string{"/blobs/" + w.blob, "/manifests/" + w.manifest} {
		all[path] = answerOf(w.T, images, "/v2/r/"+image+path)
	}
	for _, name := range []string{"alpha", "beta", "empty"} {
		refs := standin.Git(w, "", "ls-remote", "http://"+main+"/git/"+w.platform.Slug+"/"+name)
		all["refs of "+name] = answered{Body: refs}
	}
	return all
}

// onDisk is every name below dir: mode, and for a file mtime and content.
func onDisk(t *testing.T, dir string) map[string]string {
	t.Helper()
	all := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		all[strings.TrimPrefix(path, dir)] = info.Mode().String()
		if info.Mode().IsRegular() {
			raw, err := os.ReadFile(path)
			all[strings.TrimPrefix(path, dir)] += info.ModTime().Format(time.RFC3339Nano) + string(raw)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func TestItTakesOverTheVolumesOfTheJavaDaemon(t *testing.T) {
	w := newWorld(t, "git", "artifacts", "images")
	dir := t.TempDir()
	unpack(t, javaVolume, dir)
	raw, err := os.ReadFile(dir + "/answers.json")
	if err != nil {
		t.Fatal(err)
	}
	var java map[string]answered
	if err := json.Unmarshal(raw, &java); err != nil {
		t.Fatal(err)
	}
	w.s.DataDir, w.s.ArtifactsDir, w.s.ImagesDir = dir+"/state", dir+"/artifacts", dir+"/images"
	// The githost has what the mirrors have. Since the Java daemon ended, beta was
	// archived and qits-artifacts has deleted the pom.
	for _, name := range []string{"alpha", "beta", "empty"} {
		mirror := filepath.Join(w.s.DataDir, w.platform.ProjectID, name+".git")
		if err := errors.Join(os.RemoveAll(w.platform.Bare(name)), os.CopyFS(w.platform.Bare(name), os.DirFS(mirror))); err != nil {
			t.Fatal(err)
		}
	}
	w.platform.List("repo-beta", "")
	w.platform.List("repo-empty", "empty")
	w.platform.OpenStream()
	w.paths = []string{jar, stamped, tgz}
	w.images = []string{w.blob, w.manifest}
	slices.Sort(w.images)
	// Whatever is filled anew now, or passed on, is not found.
	w.files = nil
	for _, key := range []string{"/blobs/" + w.blob, "/manifests/" + w.manifest, "/manifests/1.0"} {
		w.registry.Remove(image + key)
	}
	before := onDisk(t, dir)

	m := w.start()
	m.awaitReady()
	for _, line := range []string{"inventory sync, registry files: ", "inventory sync, images: ", "initial sync complete: 2 repositories held"} {
		standin.Await(t, line, func() bool { return w.log.Count(line) == 1 })
	}
	standin.Await(t, "beta to go", func() bool { return w.log.Count("removed the mirror of project ") == 1 })
	standin.Await(t, "both fetches", func() bool { return w.log.Count("fetched ") == 2 })
	standin.Await(t, "the unfinished download to go", func() bool {
		return !slices.ContainsFunc(slices.Collect(maps.Keys(onDisk(t, w.s.ArtifactsDir))), leftOver.MatchString)
	})
	if w.log.Count("the listing names 2 repositories; 0 not held yet, to clone") != 1 || w.log.Count("the image cache holds 2 entries, ") != 1 ||
		w.log.Count("cloned ") != 0 || w.log.Count("level=WARN") != 0 {
		t.Error(w.log)
	}

	after := onDisk(t, dir)
	for name, was := range before {
		inMirror := strings.Contains(name, ".git/") // git's own business; its refs are compared below
		gone := leftOver.MatchString(name) || strings.Contains(name, "/beta.git") || strings.HasSuffix(name, pom)
		switch is, there := after[name]; {
		case there == gone && !inMirror:
			t.Errorf("%s: there: %v", name, there)
		case there && !inMirror && is != was && !strings.HasPrefix(was, "d"):
			t.Errorf("%s was changed", name)
		}
	}
	for name := range after {
		if _, was := before[name]; !was && !strings.Contains(name, ".git/") {
			t.Errorf("%s is new", name)
		}
	}
	delete(java, pom)
	delete(java, "refs of beta")
	for what, want := range java {
		var is answered
		switch {
		case strings.HasPrefix(what, "refs of "):
			is.Body = standin.Git(t, "", "ls-remote", w.mirrorOf(strings.TrimPrefix(what, "refs of ")))
		case strings.HasPrefix(what, "/artifacts/"):
			is = answerOf(t, m.main, "/artifacts/registry"+what)
		default:
			is = answerOf(t, m.images, "/v2/r/"+image+what)
		}
		if is.Status != want.Status || is.Body != want.Body || !maps.Equal(is.Header, want.Header) {
			t.Errorf("%s: %+v, Java's was %+v", what, is, want)
		}
	}
	standin.Git(t, "", "clone", "--quiet", w.mirrorOf("alpha"), t.TempDir()+"/clone")
	if asked := w.registry.Requests(); len(asked) != 0 {
		t.Error("asked the registry for", asked)
	}
	for _, path := range []string{jar, tgz, stamped} {
		if w.times(path) != 0 {
			t.Error("asked for", path)
		}
	}
}

// TestMakeTheJavaVolume writes testdata/java-volume.tar.gz with the real Java daemon:
//
//	QITS_JAVA_MIRROR=<mirror-node/target/quarkus-app/quarkus-run.jar> \
//	  go test ./internal/app -run TestMakeTheJavaVolume
//
// The jar is what "./mvnw package -DskipTests" makes in qits-mirror-node-daemon. The
// git in PATH writes the mirrors, so put the image's (Alpine 3.22) there. The one
// that is checked in was made on 2026-12-24 by version 2026.1224.30104, whose
// sources are those of release 2026.1224.33746, with git 2.49.1.
func TestMakeTheJavaVolume(t *testing.T) {
	program := os.Getenv("QITS_JAVA_MIRROR")
	if program == "" {
		t.Skip("QITS_JAVA_MIRROR is not set")
	}
	w := newWorld(t, "git", "artifacts", "images")
	standin.Bare(t, w.platform.Bare("empty"))
	w.platform.List("repo-empty", "empty")
	w.platform.OpenStream()
	w.files[tgz], w.files[stamped] = []byte("a package"), []byte("a snapshot")
	w.paths, w.images = []string{jar, pom, stamped, tgz}, []string{w.blob, w.manifest}
	slices.Sort(w.images)
	dir := t.TempDir()
	w.s.DataDir, w.s.ArtifactsDir, w.s.ImagesDir = dir+"/state", dir+"/artifacts", dir+"/images"

	java, main, images := w.java(program)
	w.recorded(main, images) // the first fills the caches
	answers, err := json.MarshalIndent(w.recorded(main, images), "", " ")
	if err != nil {
		t.Fatal(err)
	}
	_ = java.Process.Signal(syscall.SIGTERM)
	_ = java.Wait()

	// A second one is killed while it clones, downloads and fills.
	w.platform.Seed("late")
	w.platform.List("repo-late", "late")
	w.toPlatform.hold("/git/" + w.platform.ProjectID + "/late")
	half := func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Length", "2000000")
		_, _ = rw.Write(make([]byte, 100_000))
		_ = http.NewResponseController(rw).Flush()
		<-r.Context().Done()
	}
	late := standin.Digest([]byte("late"))
	w.registry.Handle(image+"/blobs/"+late, half)
	w.registry.Others(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == lateJar {
			half(rw, r)
			return
		}
		w.artifacts(rw, r)
	}))
	java, main, images = w.java(program)
	for _, url := range []string{main + "/artifacts/registry" + lateJar, images + "/v2/r/" + image + "/blobs/" + late} {
		go func() {
			if resp, err := http.Get("http://" + url); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
	}
	standin.Await(t, "all three to be under way", func() bool {
		found := map[string]bool{}
		for name := range onDisk(t, dir) {
			if match := leftOver.FindString(name); match != "" {
				found[strings.TrimSuffix(match, "/")] = true
			}
		}
		return len(found) == 3
	})
	_ = syscall.Kill(-java.Process.Pid, syscall.SIGKILL) // its git too, as when a container is killed
	_ = java.Wait()
	w.toPlatform.release("")
	if err := os.WriteFile(dir+"/answers.json", append(answers, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	pack(t, dir, javaVolume)
}

// java starts the Java daemon with w's settings and waits until it is ready.
func (w *world) java(program string) (cmd *exec.Cmd, main, images string) {
	w.Helper()
	port := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			w.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	}
	s, mainPort, imagesPort := w.s, port(), port()
	cmd = exec.Command("java", "-jar", program)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C.UTF-8"}
	for name, value := range map[string]string{
		settings.ClientID: s.ClientID, settings.ClientSecret: string(s.ClientSecret), settings.TokenURL: s.TokenURL,
		settings.GithostURL: s.GithostURL, settings.EventsURL: s.EventsURL, settings.ProjectsURL: s.ProjectsURL, settings.RegistryURL: s.RegistryURL,
		settings.DataDir: s.DataDir, settings.ArtifactsDir: s.ArtifactsDir, settings.ImagesDir: s.ImagesDir,
		settings.Artifacts: "true", settings.Images: "true", settings.BindAddress: "127.0.0.1", settings.ImagesBindAddress: "127.0.0.1",
		settings.Port: mainPort, settings.ImagesPort: imagesPort,
	} {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out standin.Log
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		w.Fatal(err)
	}
	w.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	main, images = "127.0.0.1:"+mainPort, "127.0.0.1:"+imagesPort
	standin.Await(w, "the Java daemon to have synced", func() bool {
		held := out.Count("initial sync complete") == 1 || out.Count("not held yet, to clone") == 1 && w.toPlatform.isHeld()
		return held && out.Count("inventory sync, ") >= 2
	})
	return cmd, main, images
}

func (f *front) isHeld() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.held) > 0
}

func pack(t *testing.T, dir, archive string) {
	t.Helper()
	var out bytes.Buffer
	zip, _ := gzip.NewWriterLevel(&out, gzip.BestCompression)
	files := tar.NewWriter(zip)
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		name, _ := filepath.Rel(dir, path)
		if err != nil || name == "." {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		head := &tar.Header{Name: name, Mode: int64(info.Mode().Perm()), ModTime: info.ModTime(), Format: tar.FormatPAX, Typeflag: tar.TypeDir}
		var raw []byte
		if info.Mode().IsRegular() {
			raw, err = os.ReadFile(path)
			head.Typeflag, head.Size = tar.TypeReg, int64(len(raw))
		}
		if err = cmp.Or(err, files.WriteHeader(head)); err == nil {
			_, err = files.Write(raw)
		}
		return err
	})
	if err := errors.Join(err, files.Close(), zip.Close(), os.MkdirAll(filepath.Dir(archive), 0o755), os.WriteFile(archive, out.Bytes(), 0o644)); err != nil {
		t.Fatal(err)
	}
}

func unpack(t *testing.T, archive, dir string) {
	t.Helper()
	file, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	zip, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	for files := tar.NewReader(zip); ; {
		head, err := files.Next()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, head.Name)
		if head.Typeflag == tar.TypeDir {
			if err := errors.Join(os.Mkdir(path, 0o755), os.Chmod(path, fs.FileMode(head.Mode))); err != nil {
				t.Fatal(err)
			}
			continue
		}
		raw, err := io.ReadAll(files)
		if err := errors.Join(err, os.WriteFile(path, raw, 0o644), os.Chmod(path, fs.FileMode(head.Mode)),
			os.Chtimes(path, head.ModTime, head.ModTime)); err != nil {
			t.Fatal(err)
		}
	}
}
