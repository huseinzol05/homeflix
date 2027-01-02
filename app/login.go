package app

import (
	"encoding/xml"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const agentName = "com.github.huseinzol05.homeflix"

func (a *App) agentPath() string {
	return filepath.Join(a.home, "Library/LaunchAgents", agentName+".plist")
}

func (a *App) startsAtLogin() bool { return exists(a.agentPath()) }

// startAtLogin makes macOS start Homeflix from the next login on, with the
// options it has now, and start it again after a crash. The one that runs now
// stays as it is.
func (a *App) startAtLogin(on bool) error {
	if !on {
		if err := os.Remove(a.agentPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.Contains(program, "/go-build") { // go run deletes it at the end
		return errors.New("install Homeflix first: go install ./cmd/homeflix")
	}
	if err := os.MkdirAll(filepath.Dir(a.agentPath()), 0o755); err != nil {
		return err
	}
	tmp := a.agentPath() + ".tmp"
	if err := os.WriteFile(tmp, agent(program, a.Args, toolPath(), filepath.Join(a.home, "Library/Logs/homeflix.log")), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, a.agentPath())
}

// toolPath is where ffmpeg and the programs of macOS are. At login macOS looks
// only for the latter.
func toolPath() string {
	dirs := []string{}
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if p, err := exec.LookPath(tool); err == nil && !contains(dirs, filepath.Dir(p)) {
			dirs = append(dirs, filepath.Dir(p))
		}
	}
	return strings.Join(append(dirs, "/usr/bin", "/bin", "/usr/sbin", "/sbin"), ":")
}

// agent is the file that tells macOS what to start.
func agent(program string, args []string, path, logFile string) []byte {
	var b strings.Builder
	text := func(s string) {
		b.WriteString("<string>")
		xml.EscapeText(&b, []byte(s))
		b.WriteString("</string>\n")
	}
	b.WriteString(xml.Header + `<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key>`)
	text(agentName)
	b.WriteString("<key>ProgramArguments</key><array>\n")
	for _, s := range append([]string{program}, args...) {
		text(s)
	}
	b.WriteString("</array>\n<key>EnvironmentVariables</key><dict><key>PATH</key>")
	text(path)
	b.WriteString("</dict>\n<key>StandardOutPath</key>")
	text(logFile)
	b.WriteString("<key>StandardErrorPath</key>")
	text(logFile)
	b.WriteString(`<key>RunAtLoad</key><true/>
<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
<key>ThrottleInterval</key><integer>30</integer>
<key>ProcessType</key><string>Interactive</string>
</dict></plist>
`)
	return []byte(b.String())
}
