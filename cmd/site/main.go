// Command site builds the public download site, boxsie.co.uk/veganizer, ready to
// upload: the landing page, the install scripts, the slack manifest and the
// downloads that dist/SHA256SUMS lists, with that file.
//
//	site -out <dir> -version <v> [-commit <sha>] [-dist dist] [-root .]
package main

import (
	"bytes"
	"debug/buildinfo"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"

	slackapp "veganizer/slack"
)

//go:embed index.html
var indexHTML string

var index = template.Must(template.New("index.html").Parse(indexHTML))

// sumsName is the file of -dist, as scripts/build.sh writes it, that says what
// is published.
const sumsName = "SHA256SUMS"

// labels is what the downloads table says each file is for. A file that isn't
// here is published with nothing said.
var labels = map[string]string{
	"veganizer.exe":           "windows, x64",
	"veganizer-mac-arm64.zip": "mac, apple silicon",
	"veganizer-mac-amd64.zip": "mac, intel",
	"veganizer-mac.zip":       "mac",
	"seat-linux-amd64":        "linux",
	sumsName:                  "checksums for the files above",
}

// headers is cloudflare pages' _headers file: the pages.dev copy of the site
// stays out of search engines.
const headers = "https://:project.pages.dev/*\n  X-Robots-Tag: noindex\n"

// page is what index.html is rendered with.
type page struct {
	Version   string
	Commit    string // empty when neither -commit nor the binaries say
	Downloads []download
	SlackURL  template.URL
	Manifest  string
}

// download is a row of the downloads table.
type download struct{ Name, For, Size string }

func main() {
	root := flag.String("root", ".", "repo root")
	dist := flag.String("dist", "dist", "folder scripts/build.sh wrote")
	out := flag.String("out", "", "folder to write the site into (required)")
	version := flag.String("version", "", "version the site names (required)")
	sha := flag.String("commit", "", "commit the site names (default: the one stamped into the linux binary, if any)")
	flag.Parse()
	if err := build(*root, *dist, *out, *version, *sha); err != nil {
		fmt.Fprintln(os.Stderr, "site:", err)
		os.Exit(1)
	}
}

// build writes the site into out from the repo at root and the downloads in dist.
// Nothing is written unless every download that SHA256SUMS lists is there. An
// empty sha is read from the linux binary.
func build(root, dist, out, version, sha string) error {
	if out == "" {
		return errors.New("-out is required")
	}
	if version == "" {
		return errors.New("-version is required")
	}
	manifest, err := os.ReadFile(filepath.Join(root, "slack", "manifest.yaml"))
	if err != nil {
		return err
	}
	names, err := listed(dist)
	if err != nil {
		return err
	}
	var downloads []download
	for _, name := range names {
		info, err := os.Stat(filepath.Join(dist, name))
		if err != nil {
			return fmt.Errorf("download %s: %w", name, err)
		}
		downloads = append(downloads, download{Name: name, For: labels[name], Size: size(info.Size())})
	}
	if sha == "" {
		sha = commit(filepath.Join(dist, "seat-linux-amd64"))
	}
	var html bytes.Buffer
	if err := index.Execute(&html, page{
		Version:   version,
		Commit:    sha,
		Downloads: downloads,
		SlackURL:  template.URL(slackapp.NewAppURL(string(manifest))),
		Manifest:  string(manifest),
	}); err != nil {
		return err
	}

	site := filepath.Join(out, "veganizer")
	dl := filepath.Join(site, "dl")
	if err := os.MkdirAll(dl, 0o755); err != nil {
		return err
	}
	for _, name := range names {
		if err := copyFile(filepath.Join(dl, name), filepath.Join(dist, name)); err != nil {
			return err
		}
	}
	for _, name := range []string{"install.sh", "install.ps1"} {
		if err := copyFile(filepath.Join(site, name), filepath.Join(root, "scripts", name)); err != nil {
			return err
		}
	}
	for path, content := range map[string][]byte{
		// the bytes the slack link was made from
		filepath.Join(site, "manifest.yaml"): manifest,
		filepath.Join(site, "version.txt"):   []byte(version + "\n"),
		filepath.Join(site, "index.html"):    html.Bytes(),
		filepath.Join(out, "_headers"):       []byte(headers),
	} {
		if err := os.WriteFile(path, content, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// listed is the files of dist that are published: those its SHA256SUMS names, in
// its order and each once, then SHA256SUMS itself. Anything else in dist stays
// behind.
func listed(dist string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(dist, sumsName))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", sumsName, err)
	}
	var names []string
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return nil, fmt.Errorf("%s: line %q is not a checksum and a file name", sumsName, line)
		}
		// shasum puts a * before the name of a file it read as binary
		name := strings.TrimPrefix(fields[1], "*")
		// a path could be copied from or to somewhere outside dist and dl
		if name == "" || name == "." || name == ".." || name != filepath.Base(name) || strings.ContainsAny(name, `/\`) {
			return nil, fmt.Errorf("%s: %q is not a bare file name", sumsName, name)
		}
		if name != sumsName && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return append(names, sumsName), nil
}

func copyFile(to, from string) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, data, 0o644)
}

// size is n bytes as the downloads table says it.
func size(n int64) string {
	if n < 1<<20 {
		return fmt.Sprintf("%d kb", (n+1023)/1024)
	}
	return fmt.Sprintf("%.1f mb", float64(n)/(1<<20))
}

// commit is the short revision go stamped into the binary at path, or empty if
// that can't be read.
func commit(path string) string {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return ""
	}
	return revision(info)
}

func revision(info *debug.BuildInfo) string {
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			return s.Value[:min(7, len(s.Value))]
		}
	}
	return ""
}
