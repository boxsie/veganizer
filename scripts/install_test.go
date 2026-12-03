package scripts

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"veganizer/internal/macapp"
)

const defaultBase = "https://boxsie.co.uk/veganizer/dl"

// assets are the names SHA256SUMS covers, as build.sh writes them where it finds
// lipo. Without it veganizer-mac.zip is instead a zip for each chip.
var assets = []string{"veganizer.exe", "veganizer-mac.zip", "seat-linux-amd64"}

// fakes stand in for uname, sysctl, curl and unzip. sysctl prints
// $FAKE_TRANSLATED, or fails if $FAKE_SYSCTL says to. curl serves the file the
// url ends in from $FAKE_DL. unzip is this test binary (see TestMain). All log
// how they were called.
var fakes = map[string]string{
	"sysctl": `#!/bin/sh
echo "sysctl $*" >>"$FAKE_LOG"
if [ "${FAKE_SYSCTL:-}" = fail ]; then
	echo "sysctl: unknown oid" >&2
	exit 1
fi
echo "${FAKE_TRANSLATED:-0}"
`,
	"uname": `#!/bin/sh
echo "uname $*" >>"$FAKE_LOG"
case $1 in
-s) echo "$FAKE_OS" ;;
-m) echo "$FAKE_ARCH" ;;
*) exit 1 ;;
esac
`,
	"curl": `#!/bin/sh
out= url=
while [ $# -gt 0 ]; do
	case $1 in
	-o) out=$2; shift 2 ;;
	-*) shift ;;
	*) url=$1; shift ;;
	esac
done
echo "curl $url" >>"$FAKE_LOG"
cp "$FAKE_DL/${url##*/}" "$out"
`,
	"unzip": `#!/bin/sh
echo "unzip $*" >>"$FAKE_LOG"
FAKE_UNZIP=1 exec "$FAKE_TESTBIN" "$@"
`,
}

// TestMain runs the tests, or is the fake unzip when that script runs it.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_UNZIP") != "1" {
		os.Exit(m.Run())
	}
	if err := unzip(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "unzip:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// unzip is `unzip -q <zip> -d <dir>`, keeping the files' modes.
func unzip(args []string) error {
	if len(args) != 4 || args[0] != "-q" || args[2] != "-d" {
		return fmt.Errorf("unexpected arguments %q", args)
	}
	z, err := zip.OpenReader(args[1])
	if err != nil {
		return err
	}
	defer func() { _ = z.Close() }()
	for _, f := range z.File {
		if !filepath.IsLocal(f.Name) {
			return fmt.Errorf("%q leaves the folder", f.Name)
		}
		if err := extract(f, filepath.Join(args[3], f.Name)); err != nil {
			return err
		}
	}
	return nil
}

// extract writes one entry of a zip to path.
func extract(f *zip.File, path string) error {
	if f.Mode().IsDir() {
		return os.MkdirAll(path, 0o755)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	r, err := f.Open()
	if err != nil {
		return err
	}
	data, err := io.ReadAll(r)
	if err := errors.Join(err, r.Close()); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, f.Mode().Perm()); err != nil {
		return err
	}
	return os.Chmod(path, f.Mode().Perm()) // whatever the umask is
}

// seat is a downloadable stand-in for the binary called name: it installs itself
// and ends, as `seat install` does, on the next command.
func seat(name string) string {
	return `#!/bin/sh
echo "run ` + name + ` $*" >>"$FAKE_LOG"
mkdir -p "$HOME/.local/bin"
cp "$0" "$HOME/.local/bin/seat"
printf 'next:\n  seat\n'
exit "${FAKE_EXIT:-0}"
`
}

func sumLine(content, name string) string {
	return fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(content)), name)
}

// machine is one place to run install.sh: the fakes, a download folder, and a
// home and a temp folder that start empty.
type machine struct {
	arch               string // what uname -m says
	dl, home, tmp, log string
	env                []string
}

func newMachine(t *testing.T, unameS, unameM string) *machine {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("install.sh needs a posix sh")
	}
	bin := t.TempDir()
	m := &machine{arch: unameM, dl: t.TempDir(), home: t.TempDir(), tmp: t.TempDir(),
		log: filepath.Join(t.TempDir(), "log")}
	for name, script := range fakes {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sums := ""
	for _, name := range assets {
		m.serve(t, name, seat(name))
		sums += sumLine(seat(name), name)
	}
	m.serve(t, "SHA256SUMS", sums)
	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m.env = []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + m.home, "TMPDIR=" + m.tmp,
		"FAKE_OS=" + unameS, "FAKE_ARCH=" + unameM, "FAKE_DL=" + m.dl, "FAKE_LOG=" + m.log,
		"FAKE_TESTBIN=" + testBin,
	}
	return m
}

func (m *machine) serve(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(m.dl, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// run pipes script into sh, as `curl | sh` does.
func (m *machine) run(t *testing.T, script string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errOut strings.Builder
	cmd := exec.Command("sh")
	cmd.Dir, cmd.Env = m.home, m.env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(script), &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
}

// calls is what the fakes and the downloaded binary logged.
func (m *machine) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(m.log)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func assertEmpty(t *testing.T, what, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("%s folder is not empty: %v", what, entries)
	}
}

func installSh(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// ran is the calls of a run that downloads asset from base and installs it.
func ran(base, asset string) []string {
	return []string{"uname -s", "uname -m", "curl " + base + "/" + asset, "curl " + base + "/SHA256SUMS", "run " + asset + " install"}
}

func (m *machine) assertInstalls(t *testing.T, base, asset string) {
	t.Helper()
	stdout, stderr, code := m.run(t, installSh(t))
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	// nothing comes after what `seat install` prints
	if stdout != "next:\n  seat\n" {
		t.Errorf("stdout %q", stdout)
	}
	if got, want := m.calls(t), ran(base, asset); !slices.Equal(got, want) {
		t.Errorf("calls = %q, want %q", got, want)
	}
	installed, err := os.ReadFile(filepath.Join(m.home, ".local", "bin", "seat"))
	if err != nil || string(installed) != seat(asset) {
		t.Errorf("installed %q, %v", installed, err)
	}
	assertEmpty(t, "temp", m.tmp)
}

func TestInstallShPicksTheAsset(t *testing.T) {
	for _, tc := range []struct{ os, arch, asset string }{
		{"Linux", "x86_64", "seat-linux-amd64"},
	} {
		t.Run(tc.os+"/"+tc.arch, func(t *testing.T) {
			newMachine(t, tc.os, tc.arch).assertInstalls(t, defaultBase, tc.asset)
		})
	}
}

func TestInstallShBaseURL(t *testing.T) {
	m := newMachine(t, "Linux", "x86_64")
	m.env = append(m.env, "VEGANIZER_DL=http://dl.example.test/seat")
	m.assertInstalls(t, "http://dl.example.test/seat", "seat-linux-amd64")
}

// sha256sum marks a name with * when it read the file in binary mode.
func TestInstallShBinaryModeSums(t *testing.T) {
	m := newMachine(t, "Linux", "x86_64")
	m.serve(t, "SHA256SUMS", strings.Replace(sumLine(seat("seat-linux-amd64"), "seat-linux-amd64"), "  ", " *", 1))
	m.assertInstalls(t, defaultBase, "seat-linux-amd64")
}

func TestInstallShRefusesPlatform(t *testing.T) {
	for _, tc := range []struct{ os, arch string }{
		{"Linux", "aarch64"},
		{"Darwin", "i386"},
		{"FreeBSD", "x86_64"},
		{"MINGW64_NT-10.0", "x86_64"},
	} {
		t.Run(tc.os+"/"+tc.arch, func(t *testing.T) {
			m := newMachine(t, tc.os, tc.arch)
			_, stderr, code := m.run(t, installSh(t))
			if code == 0 || !strings.Contains(stderr, tc.os+" "+tc.arch) {
				t.Errorf("exit %d, stderr %q", code, stderr)
			}
			if got, want := m.calls(t), []string{"uname -s", "uname -m"}; !slices.Equal(got, want) {
				t.Errorf("calls = %q, want %q", got, want)
			}
			assertEmpty(t, "home", m.home)
			assertEmpty(t, "temp", m.tmp)
		})
	}
}

func TestInstallShInstallsNothing(t *testing.T) {
	const asset = "seat-linux-amd64"
	remove := func(name string) func(*testing.T, *machine) {
		return func(t *testing.T, m *machine) {
			if err := os.Remove(filepath.Join(m.dl, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	sums := func(content string) func(*testing.T, *machine) {
		return func(t *testing.T, m *machine) { m.serve(t, "SHA256SUMS", content) }
	}
	for name, breakIt := range map[string]func(*testing.T, *machine){
		"changed binary":     func(t *testing.T, m *machine) { m.serve(t, asset, seat(asset)+"# changed\n") },
		"wrong checksum":     sums(sumLine("something else", asset)),
		"not listed":         sums(sumLine(seat("seat-darwin-arm64"), "seat-darwin-arm64")),
		"listed as another":  sums(sumLine(seat(asset), asset+".old")),
		"empty SHA256SUMS":   sums(""),
		"missing SHA256SUMS": remove("SHA256SUMS"),
		"missing binary":     remove(asset),
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "Linux", "x86_64")
			breakIt(t, m)
			_, stderr, code := m.run(t, installSh(t))
			if code == 0 {
				t.Errorf("exit code 0, stderr %q", stderr)
			}
			for _, call := range m.calls(t) {
				if strings.HasPrefix(call, "run ") {
					t.Errorf("the download ran: %q", call)
				}
			}
			assertEmpty(t, "home", m.home)
			assertEmpty(t, "temp", m.tmp)
		})
	}
}

func TestInstallShFailedInstall(t *testing.T) {
	m := newMachine(t, "Linux", "x86_64")
	m.env = append(m.env, "FAKE_EXIT=3")
	if _, stderr, code := m.run(t, installSh(t)); code != 3 {
		t.Errorf("exit %d, stderr %q", code, stderr)
	}
	assertEmpty(t, "temp", m.tmp)
}

// macZips are the mac downloads build.sh can make.
var macZips = []string{"veganizer-mac.zip", "veganizer-mac-arm64.zip", "veganizer-mac-amd64.zip"}

// macBinary is what the app in the zip called name runs.
func macBinary(name string) string { return "#!/bin/sh\n# the app from " + name + "\n" }

// serveMac serves every mac zip, whatever SHA256SUMS then lists, and returns the
// zips' contents by name.
func (m *machine) serveMac(t *testing.T) map[string]string {
	t.Helper()
	zips := map[string]string{}
	for _, name := range macZips {
		var buf bytes.Buffer
		if err := macapp.Write(&buf, []byte(macBinary(name)), "v-test"); err != nil {
			t.Fatal(err)
		}
		zips[name] = buf.String()
		m.serve(t, name, zips[name])
	}
	return zips
}

// shipped is a SHA256SUMS as build.sh writes it, with these mac zips.
func shipped(zips map[string]string, names ...string) string {
	sums := sumLine(seat("veganizer.exe"), "veganizer.exe")
	for _, name := range names {
		sums += sumLine(zips[name], name)
	}
	return sums + sumLine(seat("seat-linux-amd64"), "seat-linux-amd64")
}

// assertApp runs install.sh on a mac and checks that it put the app from the zip
// called asset into Applications, after checking it.
func (m *machine) assertApp(t *testing.T, asset string) {
	t.Helper()
	stdout, stderr, code := m.run(t, installSh(t))
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if stdout != "open veganizer from Applications\n" {
		t.Errorf("stdout %q", stdout)
	}

	calls := m.calls(t)
	want := []string{"uname -s", "uname -m"}
	if m.arch == "x86_64" {
		want = append(want, "sysctl -n sysctl.proc_translated")
	}
	want = append(want, "curl "+defaultBase+"/SHA256SUMS", "curl "+defaultBase+"/"+asset)
	if len(calls) != len(want)+1 || !slices.Equal(calls[:len(want)], want) {
		t.Fatalf("calls = %q, want %q and then unzip", calls, want)
	}
	last := calls[len(want)]
	if !strings.HasPrefix(last, "unzip -q "+m.tmp+"/") || !strings.Contains(last, "/"+asset+" -d "+m.tmp+"/") {
		t.Errorf("last call = %q, want %s unzipped in the temp folder", last, asset)
	}

	binary := filepath.Join(m.home, "Applications", "veganizer.app", "Contents", "MacOS", "veganizer")
	info, err := os.Stat(binary)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&0o111 == 0 {
		t.Errorf("the app's binary is not executable: %v", info.Mode())
	}
	if got, err := os.ReadFile(binary); err != nil || string(got) != macBinary(asset) {
		t.Errorf("installed %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(m.home, "Applications", "veganizer.app", "Contents", "Info.plist")); err != nil {
		t.Error(err)
	}
	assertEmpty(t, "temp", m.tmp)
}

func TestInstallShMacApp(t *testing.T) {
	for _, tc := range []struct{ arch, perChip string }{
		{"arm64", "veganizer-mac-arm64.zip"},
		{"x86_64", "veganizer-mac-amd64.zip"},
	} {
		t.Run(tc.arch+"/universal", func(t *testing.T) {
			m := newMachine(t, "Darwin", tc.arch)
			m.serve(t, "SHA256SUMS", shipped(m.serveMac(t), "veganizer-mac.zip"))
			m.assertApp(t, "veganizer-mac.zip")
		})
		t.Run(tc.arch+"/universal, binary mode sums", func(t *testing.T) {
			m := newMachine(t, "Darwin", tc.arch)
			zips := m.serveMac(t)
			m.serve(t, "SHA256SUMS", strings.ReplaceAll(shipped(zips, "veganizer-mac.zip"), "  ", " *"))
			m.assertApp(t, "veganizer-mac.zip")
		})
		t.Run(tc.arch+"/per chip", func(t *testing.T) {
			m := newMachine(t, "Darwin", tc.arch)
			m.serve(t, "SHA256SUMS", shipped(m.serveMac(t), "veganizer-mac-arm64.zip", "veganizer-mac-amd64.zip"))
			m.assertApp(t, tc.perChip)
		})
	}
}

// A Rosetta shell on an Apple-silicon mac says x86_64, and sysctl tells.
func TestInstallShRosetta(t *testing.T) {
	for name, tc := range map[string]struct{ env, asset string }{
		"translated":     {"FAKE_TRANSLATED=1", "veganizer-mac-arm64.zip"},
		"not translated": {"FAKE_TRANSLATED=0", "veganizer-mac-amd64.zip"},
		"sysctl fails":   {"FAKE_SYSCTL=fail", "veganizer-mac-amd64.zip"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "Darwin", "x86_64")
			m.env = append(m.env, tc.env)
			m.serve(t, "SHA256SUMS", shipped(m.serveMac(t), "veganizer-mac-arm64.zip", "veganizer-mac-amd64.zip"))
			m.assertApp(t, tc.asset) // which wants nothing on stderr
		})
	}
}

// An upgrade replaces the whole app and nothing else in Applications.
func TestInstallShMacReplacesTheApp(t *testing.T) {
	m := newMachine(t, "Darwin", "arm64")
	m.serve(t, "SHA256SUMS", shipped(m.serveMac(t), "veganizer-mac.zip"))
	apps := filepath.Join(m.home, "Applications")
	stale := filepath.Join(apps, "veganizer.app", "Contents", "stale")
	other := filepath.Join(apps, "other.app", "kept")
	for _, path := range []string{stale, other} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("earlier"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m.assertApp(t, "veganizer-mac.zip")
	if _, err := os.Stat(stale); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the old app's file is still there: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Error(err)
	}
}

func TestInstallShMacBadChecksum(t *testing.T) {
	const universal, perChip = "veganizer-mac.zip", "veganizer-mac-arm64.zip"
	type zips = map[string]string
	remove := func(name string) func(*testing.T, *machine, zips) {
		return func(t *testing.T, m *machine, _ zips) {
			if err := os.Remove(filepath.Join(m.dl, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		listed   []string // the mac zips SHA256SUMS starts with
		breakIt  func(*testing.T, *machine, zips)
		mismatch bool // the script gets as far as comparing
	}{
		"changed zip": {[]string{universal}, func(t *testing.T, m *machine, z zips) {
			m.serve(t, universal, z[universal]+"changed")
		}, true},
		"changed per chip zip": {[]string{perChip}, func(t *testing.T, m *machine, z zips) {
			m.serve(t, perChip, z[perChip]+"changed")
		}, true},
		"wrong sum": {[]string{universal}, func(t *testing.T, m *machine, _ zips) {
			m.serve(t, "SHA256SUMS", sumLine("something else", universal))
		}, true},
		"missing line": {nil, func(*testing.T, *machine, zips) {}, true},
		"listed as another": {nil, func(t *testing.T, m *machine, z zips) {
			m.serve(t, "SHA256SUMS", sumLine(z[perChip], perChip+".old"))
		}, true},
		"missing zip":          {[]string{universal}, remove(universal), false},
		"missing per chip zip": {[]string{perChip}, remove(perChip), false},
		"missing SHA256SUMS":   {[]string{universal}, remove("SHA256SUMS"), false},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "Darwin", "arm64")
			served := m.serveMac(t)
			m.serve(t, "SHA256SUMS", shipped(served, tc.listed...))
			tc.breakIt(t, m, served)
			stdout, stderr, code := m.run(t, installSh(t))
			if code == 0 || stdout != "" {
				t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
			}
			if tc.mismatch && !strings.Contains(stderr, "does not match SHA256SUMS; nothing installed") {
				t.Errorf("stderr %q", stderr)
			}
			for _, call := range m.calls(t) {
				if strings.HasPrefix(call, "unzip ") {
					t.Errorf("the download was unzipped: %q", call)
				}
			}
			assertEmpty(t, "home", m.home)
			assertEmpty(t, "temp", m.tmp)
		})
	}
}

// Cut anywhere before its last line, the script must call nothing.
func TestInstallShTruncated(t *testing.T) {
	m := newMachine(t, "Linux", "x86_64")
	script := installSh(t)
	last := strings.LastIndex(strings.TrimSuffix(script, "\n"), "\n") + 1
	if script[last:] != "main\n" {
		t.Fatalf("last line = %q", script[last:])
	}
	for n := range last + 1 {
		m.run(t, script[:n])
		if got := m.calls(t); got != nil {
			t.Fatalf("cut at byte %d: calls = %q", n, got)
		}
	}
	assertEmpty(t, "home", m.home)
	assertEmpty(t, "temp", m.tmp)
}
