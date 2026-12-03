package main

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	slackapp "veganizer/slack"
)

const (
	root        = "../.."
	testVersion = "v9.8.7-test"
)

// fakeSizes are the sizes of a fake dist's downloads: each its own, so that a
// table row showing another file's size shows.
var fakeSizes = map[string]int{
	"veganizer.exe":           1500,
	"veganizer-mac-arm64.zip": 2500,
	"veganizer-mac-amd64.zip": 3500,
	"veganizer-mac.zip":       2000,
	"seat-linux-amd64":        4500,
}

// ciNames are what scripts/build.sh ships without lipo, lipoNames with it.
var (
	ciNames   = []string{"veganizer.exe", "veganizer-mac-arm64.zip", "veganizer-mac-amd64.zip", "seat-linux-amd64"}
	lipoNames = []string{"veganizer.exe", "veganizer-mac.zip", "seat-linux-amd64"}
	fakeSets  = map[string][]string{"ci": ciNames, "lipo": lipoNames}
)

// unlisted is a file every fake dist holds and its SHA256SUMS leaves out.
const unlisted = "vgz-smoke.exe"

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeDist is a dist folder holding names, the SHA256SUMS that lists them and
// the unlisted file.
func fakeDist(t *testing.T, names ...string) string {
	t.Helper()
	dist := t.TempDir()
	var sums strings.Builder
	for _, name := range names {
		n, ok := fakeSizes[name]
		if !ok {
			t.Fatalf("no fake size for %s", name)
		}
		content := strings.Repeat(name+"\n", n)[:n]
		write(t, filepath.Join(dist, name), content)
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256([]byte(content)), name)
	}
	write(t, filepath.Join(dist, unlisted), "not for the site\n")
	write(t, filepath.Join(dist, "SHA256SUMS"), sums.String())
	return dist
}

// buildFrom builds from a fresh fake dist of names.
func buildFrom(t *testing.T, names []string) (dist, out string) {
	t.Helper()
	dist, out = fakeDist(t, names...), t.TempDir()
	if err := build(root, dist, out, testVersion, ""); err != nil {
		t.Fatal(err)
	}
	return dist, out
}

// buildSite builds from a fresh fake dist, as CI's is.
func buildSite(t *testing.T) (dist, out string) {
	t.Helper()
	return buildFrom(t, ciNames)
}

func read(t *testing.T, path ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(path...))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func builtPage(t *testing.T) string {
	t.Helper()
	_, out := buildSite(t)
	return read(t, out, "veganizer", "index.html")
}

type tag struct {
	name  string
	attrs map[string]string
}

var (
	tagPattern  = regexp.MustCompile(`<([a-zA-Z][a-zA-Z0-9-]*)((?:[\s/]+[^\s"'<>/=]+(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s"'<>]+))?)*)[\s/]*>`)
	attrPattern = regexp.MustCompile(`([^\s"'<>/=]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'<>]+)))?`)
)

// tags is every start tag of doc, with names lowercased and values unescaped.
func tags(doc string) []tag {
	var all []tag
	for _, m := range tagPattern.FindAllStringSubmatch(doc, -1) {
		found := tag{name: strings.ToLower(m[1]), attrs: map[string]string{}}
		for _, a := range attrPattern.FindAllStringSubmatch(m[2], -1) {
			found.attrs[strings.ToLower(a[1])] = html.UnescapeString(a[2] + a[3] + a[4])
		}
		all = append(all, found)
	}
	return all
}

func byID(t *testing.T, doc, id string) tag {
	t.Helper()
	var found []tag
	for _, e := range tags(doc) {
		if e.attrs["id"] == id {
			found = append(found, e)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d elements with id %q, want 1", len(found), id)
	}
	return found[0]
}

func TestTree(t *testing.T) {
	for set, names := range fakeSets {
		t.Run(set, func(t *testing.T) {
			dist, out := buildFrom(t, names)

			var got []string
			err := filepath.WalkDir(out, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				rel, err := filepath.Rel(out, path)
				got = append(got, filepath.ToSlash(rel))
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(got)
			want := []string{
				"_headers",
				"veganizer/dl/SHA256SUMS",
				"veganizer/index.html",
				"veganizer/install.ps1",
				"veganizer/install.sh",
				"veganizer/manifest.yaml",
				"veganizer/version.txt",
			}
			for _, name := range names {
				want = append(want, "veganizer/dl/"+name)
			}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("files:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}

			copies := map[string]string{
				"install.sh":    filepath.Join(root, "scripts", "install.sh"),
				"install.ps1":   filepath.Join(root, "scripts", "install.ps1"),
				"manifest.yaml": filepath.Join(root, "slack", "manifest.yaml"),
				"dl/SHA256SUMS": filepath.Join(dist, "SHA256SUMS"),
			}
			for _, name := range names {
				copies["dl/"+name] = filepath.Join(dist, name)
			}
			for to, from := range copies {
				if read(t, out, "veganizer", filepath.FromSlash(to)) != read(t, from) {
					t.Errorf("veganizer/%s differs from %s", to, from)
				}
			}

			if got, want := read(t, out, "_headers"), "https://:project.pages.dev/*\n  X-Robots-Tag: noindex\n"; got != want {
				t.Errorf("_headers = %q, want %q", got, want)
			}
		})
	}
}

// row is a row of the downloads table: the file's name, what it is for and its
// size.
var row = regexp.MustCompile(`<a href="/veganizer/dl/([^"]*)">[^<]*</a></td><td>([^<]*)</td><td class="n hide-s">([^<]*)</td>`)

func TestDownloadHrefs(t *testing.T) {
	for set, names := range fakeSets {
		t.Run(set, func(t *testing.T) {
			_, out := buildFrom(t, names)
			doc := read(t, out, "veganizer", "index.html")
			entries, err := os.ReadDir(filepath.Join(out, "veganizer", "dl"))
			if err != nil {
				t.Fatal(err)
			}
			var published []string
			for _, e := range entries {
				published = append(published, e.Name())
			}

			var linked []string
			for _, e := range tags(doc) {
				name, ok := strings.CutPrefix(e.attrs["href"], "/veganizer/dl/")
				if e.name != "a" || !ok {
					continue
				}
				if !slices.Contains(published, name) {
					t.Errorf("the page links to %q, which isn't published", name)
				}
				linked = append(linked, name)
			}
			// ReadDir gives published sorted
			slices.Sort(linked)
			if !slices.Equal(linked, published) {
				t.Errorf("links = %q, published = %q", linked, published)
			}
		})
	}
}

// With lipo there is one zip for both chips, and one row that says mac.
func TestSingleMacZip(t *testing.T) {
	_, out := buildFrom(t, lipoNames)
	var mac []string
	for _, m := range row.FindAllStringSubmatch(read(t, out, "veganizer", "index.html"), -1) {
		if strings.HasPrefix(m[2], "mac") {
			mac = append(mac, m[1]+": "+m[2])
		}
	}
	if want := []string{"veganizer-mac.zip: mac"}; !slices.Equal(mac, want) {
		t.Errorf("mac rows = %q, want %q", mac, want)
	}
}

// refused fails unless building from dist fails with want in the error and
// writes nothing.
func refused(t *testing.T, dist, want string) {
	t.Helper()
	out := t.TempDir()
	err := build(root, dist, out, testVersion, "")
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("build = %v, want an error with %q", err, want)
	}
	written, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 0 {
		t.Errorf("a failed build wrote %v", written)
	}
}

func TestMissingDownload(t *testing.T) {
	for _, name := range append(slices.Clone(ciNames), "SHA256SUMS") {
		t.Run(name, func(t *testing.T) {
			dist := fakeDist(t, ciNames...)
			if err := os.Remove(filepath.Join(dist, name)); err != nil {
				t.Fatal(err)
			}
			// the temp folder's path has the subtest's name in it, so the name alone
			// would prove nothing
			refused(t, dist, "download "+name+": ")
		})
	}
}

// sumsLine is a SHA256SUMS line for name. build doesn't verify the checksum.
func sumsLine(name string) string {
	return strings.Repeat("0", 64) + "  " + name + "\n"
}

func TestListedButMissing(t *testing.T) {
	dist := fakeDist(t, ciNames...)
	write(t, filepath.Join(dist, "SHA256SUMS"), read(t, dist, "SHA256SUMS")+sumsLine("veganizer-mac.zip"))
	refused(t, dist, "download veganizer-mac.zip: ")
}

func TestBadSums(t *testing.T) {
	for _, name := range []string{"../escape", "..", ".", "sub/file", `sub\file`, "/escape", ""} {
		t.Run("name", func(t *testing.T) {
			dist := fakeDist(t, ciNames...)
			// there to be copied, so that only the name can be what is refused
			write(t, filepath.Join(dist, "..", "escape"), "outside dist\n")
			// the * leaves the empty name a second field
			write(t, filepath.Join(dist, "SHA256SUMS"), sumsLine("*"+name))
			refused(t, dist, fmt.Sprintf("%q is not a bare file name", name))
		})
	}
	for _, line := range []string{"veganizer.exe", "0000  veganizer.exe  more"} {
		t.Run("line", func(t *testing.T) {
			dist := fakeDist(t, ciNames...)
			write(t, filepath.Join(dist, "SHA256SUMS"), line+"\n")
			refused(t, dist, fmt.Sprintf("line %q", line))
		})
	}
}

// shasum marks a file it read as binary with a * before the name.
func TestBinaryModeSums(t *testing.T) {
	dist, out := fakeDist(t, ciNames...), t.TempDir()
	write(t, filepath.Join(dist, "SHA256SUMS"), sumsLine("*veganizer.exe"))
	if err := build(root, dist, out, testVersion, ""); err != nil {
		t.Fatal(err)
	}
	if got, want := read(t, out, "veganizer", "dl", "veganizer.exe"), read(t, dist, "veganizer.exe"); got != want {
		t.Error("veganizer/dl/veganizer.exe differs from the dist's")
	}
	if doc := read(t, out, "veganizer", "index.html"); !strings.Contains(doc, `<a href="/veganizer/dl/veganizer.exe">veganizer.exe</a>`) {
		t.Error("no link to veganizer.exe")
	}
}

func TestListed(t *testing.T) {
	dist := t.TempDir()
	write(t, filepath.Join(dist, "SHA256SUMS"),
		sumsLine("*b")+"\n"+sumsLine("a\r")+sumsLine("b")+sumsLine("SHA256SUMS"))
	got, err := listed(dist)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"b", "a", "SHA256SUMS"}; !slices.Equal(got, want) {
		t.Errorf("listed = %q, want %q", got, want)
	}
}

func TestEmptyVersion(t *testing.T) {
	if err := build(root, fakeDist(t, ciNames...), t.TempDir(), "", ""); err == nil {
		t.Fatal("build took an empty version")
	}
}

func TestSlackLink(t *testing.T) {
	doc := builtPage(t)
	manifest := read(t, root, "slack", "manifest.yaml")

	// byID unescapes the attribute
	href := byID(t, doc, "make-app").attrs["href"]
	if want := slackapp.NewAppURL(manifest); href != want {
		t.Errorf("link = %q, want %q", href, want)
	}
	link, err := url.Parse(href)
	if err != nil {
		t.Fatal(err)
	}
	if link.Scheme != "https" || link.Host != "api.slack.com" || link.Path != "/apps" {
		t.Errorf("link goes to %s://%s%s", link.Scheme, link.Host, link.Path)
	}
	query, err := url.ParseQuery(link.RawQuery)
	if err != nil {
		t.Fatal(err)
	}
	if got := query.Get("new_app"); got != "1" {
		t.Errorf("new_app = %q", got)
	}
	if got := query.Get("manifest_yaml"); got != manifest {
		t.Errorf("manifest_yaml = %q, want %q", got, manifest)
	}
	if strings.Contains(link.RawQuery, "+") {
		t.Error("the link has a +; spaces are %20")
	}

	m := regexp.MustCompile(`(?m)^var MANIFEST = (.*);$`).FindStringSubmatch(doc)
	if m == nil {
		t.Fatal("no MANIFEST in the script")
	}
	var script string
	if err := json.Unmarshal([]byte(m[1]), &script); err != nil {
		t.Fatalf("MANIFEST %s: %v", m[1], err)
	}
	if script != manifest {
		t.Errorf("MANIFEST = %q, want %q", script, manifest)
	}
}

// The page's script has its own copy of slackapp.Name's rules, and no test can
// run it. So the table the func is tested from is read here too, beside the lines
// of script it was written for: changing either side fails a test.
func TestNameScript(t *testing.T) {
	var cases []struct {
		First string `json:"first"`
		Want  string `json:"want"`
	}
	if err := json.Unmarshal([]byte(read(t, root, "slack", "testdata", "names.json")), &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("the table is empty")
	}
	for _, c := range cases {
		if got := slackapp.Name(c.First); got != c.Want {
			t.Errorf("Name(%q) = %q, want %q", c.First, got, c.Want)
		}
	}

	// the script's two accent code points are written with a backslash
	const bs = "\x5c"
	doc := builtPage(t)
	for _, want := range []string{
		`function slug(s){ return s.toLowerCase().normalize("NFKD").replace(/[` + bs + `u0300-` + bs + `u036f]/g,"")` +
			`.replace(/[^a-z0-9]+/g,"-").replace(/^-+|-+$/g,""); }` + "\n",
		`function appName(first){
  var s = slug(first); if(!s) return "";
  return ("veganizer-" + s).slice(0,35).replace(/-+$/,"");
}
`,
		`var y = n ? MANIFEST.replace(/^  name: .*$/m, "  name: " + n)` +
			`.replace(/^    display_name: .*$/m, "    display_name: " + n) : MANIFEST;`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("the script no longer has:\n%s", want)
		}
	}
}

// The page's script renames the app by replacing these two lines.
func TestManifestNames(t *testing.T) {
	manifest := read(t, root, "slack", "manifest.yaml")
	for _, pattern := range []string{`(?m)^  name: `, `(?m)^    display_name: `} {
		if n := len(regexp.MustCompile(pattern).FindAllString(manifest, -1)); n != 1 {
			t.Errorf("%d lines match %q, want 1", n, pattern)
		}
	}
}

var cssLoad = regexp.MustCompile(`(?i)(?:url\(|@import)\s*["']?\s*(?:https?:|//)[^\s"')]*`)

// externalLoads is every place doc would load something from another host.
func externalLoads(doc string) []string {
	found := cssLoad.FindAllString(doc, -1)
	for _, e := range tags(doc) {
		for name, value := range e.attrs {
			// an <a href> is followed, not loaded
			loads := name == "src" || name == "srcset" || name == "poster" ||
				e.name == "object" && name == "data" ||
				e.name != "a" && (name == "href" || name == "xlink:href")
			if !loads {
				continue
			}
			for _, u := range strings.FieldsFunc(strings.ToLower(value), func(r rune) bool { return r == ' ' || r == ',' || r == '\t' || r == '\n' }) {
				if strings.HasPrefix(u, "http:") || strings.HasPrefix(u, "https:") || strings.HasPrefix(u, "//") {
					found = append(found, "<"+e.name+" "+name+"="+u)
				}
			}
		}
	}
	return found
}

func TestNoExternalLoads(t *testing.T) {
	for _, bad := range []string{
		`<script src="https://example.com/a.js"></script>`,
		`<script defer src=//example.com/a.js></script>`,
		`<link rel="stylesheet" href="http://example.com/a.css">`,
		`<img alt="" src='//example.com/a.png'>`,
		`<img src="a.png" srcset="a.png 1x, https://example.com/b.png 2x">`,
		`<style>@import "https://example.com/a.css";</style>`,
		`<style>@font-face{font-family:x;src:url(//example.com/x.woff2)}</style>`,
		`<div style="background:url('https://example.com/a.png')"></div>`,
	} {
		if len(externalLoads(bad)) == 0 {
			t.Errorf("the check misses %s", bad)
		}
	}
	if found := externalLoads(builtPage(t)); len(found) != 0 {
		t.Errorf("the page loads from another host: %q", found)
	}
}

func TestNothingSent(t *testing.T) {
	doc := builtPage(t)
	lower := strings.ToLower(doc)
	for _, banned := range []string{
		"<form", "fetch(", "xmlhttprequest", "sendbeacon", "websocket", "eventsource",
		// other ways to send or to take typed text
		"new image", ".src", "<textarea", "contenteditable",
	} {
		if strings.Contains(lower, banned) {
			t.Errorf("the page has %q", banned)
		}
	}

	inputs := 0
	for _, e := range tags(doc) {
		if e.name != "input" {
			continue
		}
		inputs++
		kind, id, name := strings.ToLower(e.attrs["type"]), e.attrs["id"], e.attrs["name"]
		if kind != "radio" && id != "first-name" {
			t.Errorf("input %v is neither a radio nor the name box", e.attrs)
		}
		if kind == "password" || strings.Contains(strings.ToLower(id+" "+name), "token") {
			t.Errorf("input %v could take a token", e.attrs)
		}
	}
	// an input the parser skipped would go unchecked
	if n := strings.Count(lower, "<input"); inputs != n || n == 0 {
		t.Errorf("checked %d of %d inputs", inputs, n)
	}
	if box := byID(t, doc, "first-name"); box.attrs["type"] != "text" || box.attrs["maxlength"] != "40" {
		t.Errorf("name box = %v", box.attrs)
	}
}

var lanDetail = regexp.MustCompile(`(?i)\.lan\b|op://|\b(?:10(?:\.\d{1,3}){3}|172\.(?:1[6-9]|2\d|3[01])(?:\.\d{1,3}){2}|192\.168(?:\.\d{1,3}){2})\b`)

func TestNothingFromTheLAN(t *testing.T) {
	for _, bad := range []string{"http://printer.lan/x", "HTTP://NAS.LAN:8080/",
		"op://vault/item", "10.0.0.1", "172.16.0.9", "172.31.255.254", "192.168.1.20:8080"} {
		if !lanDetail.MatchString(bad) {
			t.Errorf("the check misses %s", bad)
		}
	}
	for _, fine := range []string{"https://boxsie.co.uk/veganizer", "https://example.com/x.language", "110.0.0.1", "172.32.0.1", "192.169.0.1"} {
		if lanDetail.MatchString(fine) {
			t.Errorf("the check takes %s for the lan", fine)
		}
	}

	_, out := buildSite(t)
	for _, name := range []string{"index.html", "install.sh", "install.ps1", "manifest.yaml"} {
		if found := lanDetail.FindAllString(read(t, out, "veganizer", name), -1); found != nil {
			t.Errorf("%s has %q", name, found)
		}
	}
}

func TestPage(t *testing.T) {
	doc := builtPage(t)

	if want := "<title>veganizer · takes the meat out of the proxy</title>"; !strings.Contains(doc, want) {
		t.Errorf("no %s", want)
	}
	meta := map[string]string{}
	var parts []string
	for _, e := range tags(doc) {
		switch e.name {
		case "meta":
			meta[e.attrs["name"]+e.attrs["property"]] = e.attrs["content"]
		case "header", "section", "footer":
			parts = append(parts, e.name+"."+e.attrs["class"]+"#"+e.attrs["id"])
		}
		if _, ok := e.attrs["download"]; ok {
			t.Errorf("<%s %v> has a download attribute", e.name, e.attrs)
		}
	}
	for _, name := range []string{"description", "og:title", "og:description"} {
		if meta[name] == "" {
			t.Errorf("no %s meta tag", name)
		}
	}
	if meta["robots"] != "noindex" {
		t.Errorf("robots = %q, want noindex", meta["robots"])
	}

	want := []string{
		"header.hero#top",
		"section.cut#what",
		"section.cut#before",
		"section.cut#install",
		"section.cut#slack",
		"section.cut#run",
		"section.cut#tokens",
		"section.cut#wrong",
		"footer.#",
	}
	if !slices.Equal(parts, want) {
		t.Errorf("parts = %q, want %q", parts, want)
	}

	if hero := byID(t, doc, "hero-get"); hero.name != "a" || hero.attrs["href"] != "#install" {
		t.Errorf("hero button = <%s %v>, want a link to #install", hero.name, hero.attrs)
	}
}

var (
	anyTag          = regexp.MustCompile(`<[^>]*>`)
	terminalCommand = regexp.MustCompile(`\bseat (?:setup|run|claude)\b`)
)

// terminalCommands is every old terminal command doc says. The tags are taken out
// first: so that markup or a line break between the two words hides nothing, and
// so that the class of the claude seats isn't taken for a command.
func terminalCommands(doc string) []string {
	text := strings.Join(strings.Fields(anyTag.ReplaceAllString(doc, "")), " ")
	return terminalCommand.FindAllString(text, -1)
}

// The app is set up in the browser: the page gives no terminal command for it.
func TestNoTerminalCommands(t *testing.T) {
	for _, bad := range []string{
		`<code>seat setup</code>`,
		`<code>seat</code> <code>setup</code>`,
		`seat run`,
		"seat\nclaude --x",
	} {
		if len(terminalCommands(bad)) == 0 {
			t.Errorf("the check misses %q", bad)
		}
	}
	if fine := `<div class="seat claude"><b>your claude</b></div>`; len(terminalCommands(fine)) != 0 {
		t.Errorf("the check takes %s for a command", fine)
	}

	doc := builtPage(t)
	if found := terminalCommands(doc); found != nil {
		t.Errorf("the page has %q", found)
	}
	if strings.Contains(doc, "channelsEnabled") {
		t.Error("the page has channelsEnabled")
	}
}

// section is what the page's section with id holds.
func section(t *testing.T, doc, id string) string {
	t.Helper()
	m := regexp.MustCompile(`(?s)<section class="cut" id="` + id + `">(.*?)</section>`).FindStringSubmatch(doc)
	if m == nil {
		t.Fatalf("no section %q", id)
	}
	return m[1]
}

// The app links no installer for claude code, so the page doesn't say it does.
func TestPrepList(t *testing.T) {
	before := section(t, builtPage(t), "before")
	const want = `<li><span>claude code installed and logged in (veganizer checks both when it opens).</span></li>`
	if !strings.Contains(before, want) {
		t.Errorf("no %q", want)
	}
	for _, unwanted := range []string{"links the installer", "bedrock"} {
		if strings.Contains(before, unwanted) {
			t.Errorf("the section has %q", unwanted)
		}
	}
}

func TestOpenTheShop(t *testing.T) {
	run := section(t, builtPage(t), "run")

	var got []string
	for _, m := range regexp.MustCompile(`<div class="step">\s*<b>(.*?)</b>`).FindAllStringSubmatch(run, -1) {
		got = append(got, m[1])
	}
	want := []string{"open veganizer", "four steps", "talk to your claude"}
	if !slices.Equal(got, want) {
		t.Errorf("steps = %q, want %q", got, want)
	}
	// a step without a <b> label would not be in got
	if n := strings.Count(run, `class="step"`); n != len(want) {
		t.Errorf("%d steps, want %d", n, len(want))
	}

	for _, want := range []string{
		"127.0.0.1",
		`<p>in the room, <code>@</code>-mention your bot with a question. it shows in veganizer's chat, ` +
			`the draft goes to slack's home tab, and it posts once you approve it.</p>`,
	} {
		if !strings.Contains(run, want) {
			t.Errorf("no %q", want)
		}
	}
	for _, unwanted := range []string{"<pre", "mcp-config"} {
		if strings.Contains(run, unwanted) {
			t.Errorf("the section has %q", unwanted)
		}
	}
}

func TestColdRoom(t *testing.T) {
	tokens := section(t, builtPage(t), "tokens")
	for _, want := range []string{
		`<li>veganizer's page is served only to your own machine (127.0.0.1), with a key only the tab it opened holds.</li>`,
		`<li>room questions run on your claude plan; veganizer shows how many it answered today.</li>`,
	} {
		if !strings.Contains(tokens, want) {
			t.Errorf("no %q", want)
		}
	}
}

func TestTroubleshooting(t *testing.T) {
	wrong := section(t, builtPage(t), "wrong")

	// each entry's summary, without its tags, and what it says
	entries := map[string]string{}
	for _, m := range regexp.MustCompile(`(?s)<summary>(.*?)</summary><div>(.*?)</div></details>`).FindAllStringSubmatch(wrong, -1) {
		entries[anyTag.ReplaceAllString(m[1], "")] = m[2]
	}
	// an entry the pattern skipped would go unchecked
	if n := strings.Count(wrong, "<summary"); len(entries) != n || n == 0 {
		t.Fatalf("read %d of %d entries", len(entries), n)
	}

	for summary, wants := range map[string][]string{
		"veganizer didn't open a tab":          {"already running", "127.0.0.1", "firewall or proxy"},
		"claude not found":                     {"<p>veganizer says claude code isn't on this laptop. install claude code, then press check again.</p>"},
		"claude says I'm logged out":           {"open a terminal once and run <code>claude auth login</code>", "reopen veganizer"},
		"my mac says it can't check veganizer": {`href="#unsigned"`},
		"the bot never answers in the room":    {"/invite @", "veganizer's settings"},
		"my claude can't ask theirs":           {"rail's teammate box", "veganizer's settings"},
	} {
		body, ok := entries[summary]
		if !ok {
			t.Errorf("no entry %q", summary)
			continue
		}
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%q doesn't say %q", summary, want)
			}
		}
	}
	for summary := range entries {
		for _, gone := range []string{"seat run log", "channels are blocked", "fighting over the room", "claude session not connected"} {
			if strings.Contains(summary, gone) {
				t.Errorf("the entry %q is still there", summary)
			}
		}
	}
}

// The unsigned slip and the one-liners are about veganizer.exe and the mac zips.
func TestUnsignedSlip(t *testing.T) {
	doc := builtPage(t)
	for _, unwanted := range []string{"seat-windows-amd64.exe", "seat-darwin-", "Unblock-File", "console program"} {
		if strings.Contains(doc, unwanted) {
			t.Errorf("the page has %q", unwanted)
		}
	}
	// macos 15 and later don't let a right-click past gatekeeper
	for _, unwanted := range []string{"right-click", "right click"} {
		if strings.Contains(strings.ToLower(doc), unwanted) {
			t.Errorf("the page has %q", unwanted)
		}
	}
	for _, want := range []string{
		`<dd>smartscreen says 'windows protected your pc': more info → run anyway.</dd>`,
		`System Settings → Privacy &amp; Security`,
		`click Open Anyway`,
		`puts veganizer in your start menu`,
		`puts veganizer in <code>~/Applications</code>`,
		`chmod +x seat-linux-amd64`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("no %q", want)
		}
	}

	mac := regexp.MustCompile(`<dt>mac</dt>\s*<dd>(.*?)</dd>`).FindStringSubmatch(doc)
	if mac == nil {
		t.Fatal("no mac entry in the slip")
	}
	const want = `unzip it and drag veganizer to Applications. The first open says it can't check veganizer: ` +
		`open System Settings → Privacy &amp; Security, scroll down, click Open Anyway, then open veganizer again.`
	if mac[1] != want {
		t.Errorf("mac entry = %q, want %q", mac[1], want)
	}
	for _, unwanted := range []string{"xattr", "chmod"} {
		if strings.Contains(mac[1], unwanted) {
			t.Errorf("the mac entry has %q", unwanted)
		}
	}
}

func TestInstallText(t *testing.T) {
	doc := builtPage(t)
	const linux = `on linux it runs <code>seat install</code> and prints the next command.`
	for _, want := range []string{
		`<p>the script downloads veganizer, checks its sha256 against SHA256SUMS and installs it. ` +
			`then open veganizer: from the start menu on windows, from Applications on a mac. ` +
			linux + ` to upgrade, run the same line again.</p>`,
		`<p>on windows, double-click veganizer.exe. on a mac, unzip it, drag veganizer to Applications and open it. ` +
			`on linux, run <code>./seat-linux-amd64 install</code> from where you saved it.</p>`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("no %q", want)
		}
	}

	// the download leads; the one-liners come second
	install, at := section(t, doc, "install"), -1
	for _, want := range []string{
		`<a href="/veganizer/dl/veganizer.exe">`,
		`<a href="/veganizer/dl/SHA256SUMS">`,
		`<p class="meta">version `,
		`<h3>or one line, and no warning</h3>`,
		`<div class="tabs">`,
		`irm https://boxsie.co.uk/veganizer/install.ps1`,
	} {
		i := strings.Index(install, want)
		if i <= at {
			t.Errorf("%q is missing or out of order in the install section", want)
		}
		at = i
	}
	if strings.Contains(doc, "or download it yourself") {
		t.Error(`the page has "or download it yourself"`)
	}

	// the setup steps, tokens and troubleshooting are left out
	setup := regexp.MustCompile(`(?s)<section class="cut" id="(?:run|tokens|wrong)">.*?</section>`)
	if n := len(setup.FindAllString(doc, -1)); n != 3 {
		t.Fatalf("left out %d sections, want 3", n)
	}
	rest := strings.Replace(setup.ReplaceAllString(doc, ""), linux, "", 1)
	// so that markup or a line break between the two words hides nothing
	rest = regexp.MustCompile(`</?(?:code|b|span)\b[^>]*>`).ReplaceAllString(rest, "")
	rest = strings.Join(strings.Fields(rest), " ")
	if n := strings.Count(rest, "seat install"); n != 0 {
		t.Errorf("the page says seat install %d times outside the linux sentence", n)
	}
}

func TestVersionAndSizes(t *testing.T) {
	dist, out := buildSite(t)
	doc := read(t, out, "veganizer", "index.html")

	if got := read(t, out, "veganizer", "version.txt"); got != testVersion+"\n" {
		t.Errorf("version.txt = %q", got)
	}
	for _, want := range []string{
		"version <code>" + testVersion + "</code>",
		`<span class="sign">veganizer</span> &nbsp;` + testVersion,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("no %q", want)
		}
	}
	// the fake binaries carry no build info
	for _, unwanted := range []string{"built from", "v0.1.0", "460c86d"} {
		if strings.Contains(doc, unwanted) {
			t.Errorf("the page has %q", unwanted)
		}
	}
	var got []string
	for _, m := range row.FindAllStringSubmatch(doc, -1) {
		got = append(got, strings.Join(m[1:], " | "))
	}
	want := []string{
		"veganizer.exe | windows, x64 | 2 kb",
		"veganizer-mac-arm64.zip | mac, apple silicon | 3 kb",
		"veganizer-mac-amd64.zip | mac, intel | 4 kb",
		"seat-linux-amd64 | linux | 5 kb",
		"SHA256SUMS | checksums for the files above | " + size(int64(len(read(t, dist, "SHA256SUMS")))),
	}
	if !slices.Equal(got, want) {
		t.Errorf("rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestSize(t *testing.T) {
	for n, want := range map[int64]string{
		1:           "1 kb",
		1024:        "1 kb",
		1025:        "2 kb",
		1<<20 - 1:   "1024 kb",
		1 << 20:     "1.0 mb",
		10_276_045:  "9.8 mb",
		25 << 20:    "25.0 mb",
		3<<20 + 1e5: "3.1 mb",
	} {
		if got := size(n); got != want {
			t.Errorf("size(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestCommit(t *testing.T) {
	stamped := &debug.BuildInfo{Settings: []debug.BuildSetting{
		{Key: "vcs", Value: "git"},
		{Key: "vcs.revision", Value: "0123456789abcdef0123456789abcdef01234567"},
	}}
	if got := revision(stamped); got != "0123456" {
		t.Errorf("revision = %q, want 0123456", got)
	}
	if got := revision(&debug.BuildInfo{}); got != "" {
		t.Errorf("revision without a stamp = %q", got)
	}

	var doc bytes.Buffer
	if err := index.Execute(&doc, page{Version: testVersion, Commit: "0123456"}); err != nil {
		t.Fatal(err)
	}
	// the downloads' meta line and the footer
	if n := strings.Count(doc.String(), "built from <code>0123456</code>"); n != 2 {
		t.Errorf("the commit shows %d times, want 2", n)
	}
}

// wantCommit fails unless doc says "built from sha" in the downloads' meta line
// and in the footer, and nowhere else. An empty sha wants no "built from" at all.
func wantCommit(t *testing.T, doc, sha string) {
	t.Helper()
	want := 0
	if sha != "" {
		want = 2
		built := " · built from <code>" + sha + "</code>"
		for _, line := range []string{
			`<p class="meta">version <code>` + testVersion + "</code>" + built,
			`<span class="sign">veganizer</span> &nbsp;` + testVersion + built,
		} {
			if !strings.Contains(doc, line) {
				t.Errorf("no %q", line)
			}
		}
	}
	if n := strings.Count(doc, "built from"); n != want {
		t.Errorf(`"built from" shows %d times, want %d`, n, want)
	}
}

// This runs main, so that the flag's name and its way to the page are covered.
func TestCommitFlag(t *testing.T) {
	args, flags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = args, flags })
	out := t.TempDir()
	flag.CommandLine = flag.NewFlagSet("site", flag.ExitOnError)
	os.Args = []string{"site", "-root", root, "-dist", fakeDist(t, ciNames...), "-out", out, "-version", testVersion, "-commit", "fedcba9"}
	main()
	wantCommit(t, read(t, out, "veganizer", "index.html"), "fedcba9")
}

// stamped is a minimal binary that debug/buildinfo reads revision from: an elf
// header, one writable segment and go's build info blob in it.
func stamped(t *testing.T, revision string) []byte {
	t.Helper()
	blob := make([]byte, 32)
	copy(blob, "\xff Go buildinf:")
	blob[15] = 2 // the strings follow the header
	// go frames the settings with a 16 byte marker on each side
	marker := strings.Repeat("-", 16)
	for _, s := range []string{"go1.26.8", marker + "build\tvcs.revision=" + revision + "\n" + marker} {
		blob = append(binary.AppendUvarint(blob, uint64(len(s))), s...)
	}
	header := elf.Header64{
		Ident:     [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Version:   uint32(elf.EV_CURRENT),
		Phoff:     64, // right after this header
		Phentsize: 56,
		Phnum:     1,
	}
	segment := elf.Prog64{
		Type:   uint32(elf.PT_LOAD),
		Flags:  uint32(elf.PF_R | elf.PF_W),
		Off:    64 + 56,
		Vaddr:  0x1000,
		Filesz: uint64(len(blob)),
		Memsz:  uint64(len(blob)),
	}
	var bin bytes.Buffer
	for _, part := range []any{header, segment, blob} {
		if err := binary.Write(&bin, binary.LittleEndian, part); err != nil {
			t.Fatal(err)
		}
	}
	return bin.Bytes()
}

func TestBuildCommit(t *testing.T) {
	const revision = "0123456789abcdef0123456789abcdef01234567"
	for _, c := range []struct {
		name    string
		stamped bool
		sha     string
		want    string
	}{
		{name: "neither"},
		{name: "stamp", stamped: true, want: "0123456"},
		{name: "flag", sha: "fedcba9", want: "fedcba9"},
		{name: "flag over stamp", stamped: true, sha: "fedcba9", want: "fedcba9"},
		{name: "long flag kept whole", sha: "fedcba9876543210", want: "fedcba9876543210"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dist, out := fakeDist(t, ciNames...), t.TempDir()
			if c.stamped {
				if err := os.WriteFile(filepath.Join(dist, "seat-linux-amd64"), stamped(t, revision), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := build(root, dist, out, testVersion, c.sha); err != nil {
				t.Fatal(err)
			}
			wantCommit(t, read(t, out, "veganizer", "index.html"), c.want)
		})
	}
}
