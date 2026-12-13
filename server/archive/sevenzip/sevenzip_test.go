package sevenzip

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// makeArchive builds a stored 7z with the installed 7z program (the test is skipped when there is none).
func makeArchive(t *testing.T, files map[string][]byte, extra ...string) string {
	t.Helper()

	prog, err := exec.LookPath("7z")
	if err != nil {
		t.Skip("no 7z program on this machine")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "src")

	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}

	for name, b := range files {
		if err := os.WriteFile(filepath.Join(src, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	out := filepath.Join(dir, "a.7z")
	args := append([]string{"a", "-bd", "-m0=Copy", out, filepath.Join(src, "*")}, extra...)

	if o, err := exec.Command(prog, args...).CombinedOutput(); err != nil {
		t.Fatalf("7z: %v\n%s", err, o)
	}

	return out
}

func sample() map[string][]byte {
	files := map[string][]byte{"empty.txt": {}}

	for i := 1; i <= 40; i++ {
		files[fmt.Sprintf("course-%d.bin", i)] = bytes.Repeat([]byte{byte(i)}, 100+i*7)
		files[fmt.Sprintf("course-%d-metadata.json", i)] = []byte(fmt.Sprintf(`{"n":%d}`, i))
	}

	return files
}

func check(t *testing.T, path string, files map[string][]byte) {
	t.Helper()

	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	seen := 0

	for _, e := range a.Entries {
		want, ok := files[e.Name]
		if !ok {
			t.Fatalf("unexpected entry %q", e.Name)
		}

		seen++

		if len(want) == 0 {
			if !e.Empty {
				t.Errorf("%s should be empty", e.Name)
			}

			continue
		}

		got, err := a.Read(e)
		if err != nil {
			t.Fatalf("%s: %v", e.Name, err)
		}

		if !bytes.Equal(got, want) {
			t.Errorf("%s: wrong bytes", e.Name)
		}

		if !e.HasCRC {
			t.Errorf("%s: no CRC", e.Name)
		}
	}

	if seen != len(files) {
		t.Errorf("saw %d entries, want %d", seen, len(files))
	}
}

func TestStoredArchive(t *testing.T) {
	files := sample()
	check(t, makeArchive(t, files), files) // the header is LZMA-packed by default
}

func TestUnpackedHeader(t *testing.T) {
	files := sample()
	check(t, makeArchive(t, files, "-mhc=off"), files) // a plain header
}

func TestCompressedArchiveRefused(t *testing.T) {
	prog, err := exec.LookPath("7z")
	if err != nil {
		t.Skip("no 7z program on this machine")
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "x.bin")

	if err := os.WriteFile(src, bytes.Repeat([]byte("abc"), 5000), 0o644); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "c.7z")
	if o, err := exec.Command(prog, "a", "-bd", out, src).CombinedOutput(); err != nil {
		t.Fatalf("7z: %v\n%s", err, o)
	}

	if _, err := Open(out); err == nil {
		t.Fatal("a compressed archive should be refused")
	}
}

func TestNotAnArchive(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.7z")

	if err := os.WriteFile(p, []byte("this is not a 7z archive at all, just text, long enough"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(p); err == nil {
		t.Fatal("garbage should be refused")
	}
}
