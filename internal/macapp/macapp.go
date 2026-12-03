// Package macapp writes veganizer.app, the mac bundle, as a zip.
package macapp

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"io/fs"
	"time"
)

// plist is Info.plist, with the version to be filled in twice. LSUIElement keeps
// the app out of the dock: its window is a browser tab.
const plist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleExecutable</key>
	<string>veganizer</string>
	<key>CFBundleIdentifier</key>
	<string>uk.co.boxsie.veganizer</string>
	<key>CFBundleName</key>
	<string>veganizer</string>
	<key>CFBundlePackageType</key>
	<string>APPL</string>
	<key>CFBundleShortVersionString</key>
	<string>%[1]s</string>
	<key>CFBundleVersion</key>
	<string>%[1]s</string>
	<key>LSMinimumSystemVersion</key>
	<string>12.0</string>
	<key>LSUIElement</key>
	<true/>
</dict>
</plist>
`

// Write writes to w a zip holding veganizer.app, which runs the mac binary exe
// and is labelled version.
func Write(w io.Writer, exe []byte, version string) error {
	var escaped bytes.Buffer
	if err := xml.EscapeText(&escaped, []byte(version)); err != nil {
		return fmt.Errorf("macapp: %w", err)
	}
	z := zip.NewWriter(w)
	now := time.Now()
	for _, f := range []struct {
		name string // a folder's ends in /
		mode fs.FileMode
		data []byte
	}{
		{"veganizer.app/", fs.ModeDir | 0o755, nil},
		{"veganizer.app/Contents/", fs.ModeDir | 0o755, nil},
		{"veganizer.app/Contents/Info.plist", 0o644, fmt.Appendf(nil, plist, escaped.String())},
		{"veganizer.app/Contents/MacOS/", fs.ModeDir | 0o755, nil},
		{"veganizer.app/Contents/MacOS/veganizer", 0o755, exe},
	} {
		h := &zip.FileHeader{Name: f.name, Method: zip.Deflate, Modified: now}
		if f.mode.IsDir() {
			h.Method = zip.Store
		}
		h.SetMode(f.mode)
		out, err := z.CreateHeader(h)
		if err != nil {
			return fmt.Errorf("macapp: %s: %w", f.name, err)
		}
		if _, err := out.Write(f.data); err != nil {
			return fmt.Errorf("macapp: %s: %w", f.name, err)
		}
	}
	if err := z.Close(); err != nil {
		return fmt.Errorf("macapp: %w", err)
	}
	return nil
}
