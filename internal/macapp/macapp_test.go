package macapp

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"maps"
	"strings"
	"testing"
)

// unpacked writes the zip for exe and version and reads it back, by name.
func unpacked(t *testing.T, exe []byte, version string) (modes map[string]fs.FileMode, data map[string][]byte) {
	t.Helper()
	var buf bytes.Buffer
	if err := Write(&buf, exe, version); err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	modes, data = map[string]fs.FileMode{}, map[string][]byte{}
	for _, f := range z.File {
		modes[f.Name] = f.Mode()
		if f.Mode().IsDir() {
			continue
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(r)
		if err := errors.Join(err, r.Close()); err != nil {
			t.Fatal(err)
		}
		data[f.Name] = content
	}
	return modes, data
}

// keys reads a plist's one dict. A string is its text; true and false are their
// element's name.
func keys(t *testing.T, plist []byte) map[string]string {
	t.Helper()
	var doc struct {
		XMLName xml.Name `xml:"plist"`
		Dict    struct {
			Items []struct {
				XMLName xml.Name
				Text    string `xml:",chardata"`
			} `xml:",any"`
		} `xml:"dict"`
	}
	if err := xml.Unmarshal(plist, &doc); err != nil {
		t.Fatalf("%v:\n%s", err, plist)
	}
	items := doc.Dict.Items
	if len(items)%2 != 0 {
		t.Fatalf("a key without a value:\n%s", plist)
	}
	out := map[string]string{}
	for i := 0; i < len(items); i += 2 {
		key, value := items[i], items[i+1]
		if key.XMLName.Local != "key" {
			t.Fatalf("<%s> where a key goes:\n%s", key.XMLName.Local, plist)
		}
		switch kind := value.XMLName.Local; kind {
		case "string":
			out[key.Text] = value.Text
		case "true", "false":
			out[key.Text] = "<" + kind + ">"
		default:
			t.Fatalf("%s is a <%s>", key.Text, kind)
		}
	}
	return out
}

func TestWrite(t *testing.T) {
	const (
		info = "veganizer.app/Contents/Info.plist"
		bin  = "veganizer.app/Contents/MacOS/veganizer"
	)
	exe := []byte("\xcf\xfa\xed\xfe a fake binary")
	modes, data := unpacked(t, exe, "1a2b3c4")

	wantModes := map[string]fs.FileMode{
		"veganizer.app/":                fs.ModeDir | 0o755,
		"veganizer.app/Contents/":       fs.ModeDir | 0o755,
		info:                            0o644,
		"veganizer.app/Contents/MacOS/": fs.ModeDir | 0o755,
		bin:                             0o755,
	}
	if !maps.Equal(modes, wantModes) {
		t.Errorf("modes = %v, want %v", modes, wantModes)
	}
	if modes[bin]&0o111 == 0 {
		t.Errorf("the binary is not executable: %v", modes[bin])
	}
	if modes[info]&0o111 != 0 {
		t.Errorf("Info.plist is executable: %v", modes[info])
	}
	if !bytes.Equal(data[bin], exe) {
		t.Errorf("binary = %q, want %q", data[bin], exe)
	}

	want := map[string]string{
		"CFBundleExecutable":         "veganizer",
		"CFBundleIdentifier":         "uk.co.boxsie.veganizer",
		"CFBundleName":               "veganizer",
		"CFBundlePackageType":        "APPL",
		"CFBundleShortVersionString": "1a2b3c4",
		"CFBundleVersion":            "1a2b3c4",
		"LSMinimumSystemVersion":     "12.0",
		"LSUIElement":                "<true>",
	}
	if got := keys(t, data[info]); !maps.Equal(got, want) {
		t.Errorf("Info.plist = %q, want %q", got, want)
	}
}

func TestWriteEscapesTheVersion(t *testing.T) {
	const version = `v1 <"&'> %s`
	_, data := unpacked(t, nil, version)
	plist := data["veganizer.app/Contents/Info.plist"]
	got := keys(t, plist)
	if got["CFBundleVersion"] != version || got["CFBundleShortVersionString"] != version {
		t.Errorf("versions = %q, want %q", got, version)
	}
	if strings.Contains(string(plist), "<\"&") {
		t.Errorf("unescaped:\n%s", plist)
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestWriteFails(t *testing.T) {
	if err := Write(brokenWriter{}, []byte("x"), "v"); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("err = %v", err)
	}
}
