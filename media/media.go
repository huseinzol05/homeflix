// Package media finds movies on disk and prepares them for the TV with ffmpeg.
package media

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// MinSize leaves out screen recordings and chat videos.
const MinSize = 100 << 20

var extensions = map[string]bool{".mp4": true, ".m4v": true, ".mov": true, ".mkv": true, ".avi": true, ".webm": true, ".ts": true, ".wmv": true, ".mpg": true, ".mpeg": true}

// Movie is one video file.
type Movie struct {
	ID       string     `json:"id"`
	Path     string     `json:"path"`
	Size     int64      `json:"size"`
	Modified int64      `json:"modified"`
	Title    string     `json:"title"`
	Year     int        `json:"year"`
	Episode  *Episode   `json:"episode"`
	Duration float64    `json:"duration"`
	Width    int        `json:"width"`
	Height   int        `json:"height"`
	HDR      bool       `json:"hdr"`
	FPS      float64    `json:"fps"`
	Direct   bool       `json:"direct"` // the TV can play the file as it is
	Subs     []Subtitle `json:"subs"`
	Remote   bool       `json:"remote"` // not on this computer, so reading all of it is slow

	// URL turns a remote path into an address ffmpeg can read.
	URL func(path string) string `json:"-"`
}

// input is the ffmpeg arguments that open path, which is the movie or a file
// next to it.
func (m *Movie) input(path string) []string {
	if m.Remote {
		return []string{"-reconnect", "1", "-reconnect_on_network_error", "1", "-reconnect_delay_max", "5", "-i", m.URL(path)}
	}
	return []string{"-i", "file:" + path}
}

// Subtitle is a text track inside the movie, or a file next to it.
type Subtitle struct {
	Label    string `json:"label"`
	Language string `json:"language"`
	Stream   int    `json:"stream"` // stream index in the movie, when Path is empty
	Path     string `json:"path"`
	Modified int64  `json:"modified"` // of the file at Path
}

// Extensions are the video and subtitle files worth listing, without dots.
func Extensions() []string {
	out := []string{"srt", "vtt", "ass"}
	for e := range extensions {
		out = append(out, e[1:])
	}
	sort.Strings(out)
	return out
}

// IsVideo reports whether name looks like a video file.
func IsVideo(name string) bool { return extensions[strings.ToLower(filepath.Ext(name))] }

// Find lists the video files under folders.
func Find(folders []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, root := range folders {
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			name := d.Name()
			if d.IsDir() {
				depth := strings.Count(strings.TrimPrefix(p, root), string(filepath.Separator))
				if p != root && (strings.HasPrefix(name, ".") || strings.HasSuffix(name, "library") || name == "node_modules" || depth > 5) {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(name, ".") || !extensions[strings.ToLower(filepath.Ext(name))] || seen[p] {
				return nil
			}
			if i, err := d.Info(); err == nil && i.Mode().IsRegular() && Wanted(p, i.Size()) {
				seen[p] = true
				out = append(out, p)
			}
			return nil
		})
	}
	sort.Strings(out)
	return out
}

// ID names a file by its path.
func ID(path string) string {
	h := sha256.Sum256([]byte(path))
	return hex.EncodeToString(h[:8])
}

var (
	yearRE  = regexp.MustCompile(`^(19|20)\d\d$`)
	junkRE  = regexp.MustCompile(`(?i)^(2160p|1080p|720p|480p|4k|uhd|web|webrip|web-dl|bluray|brrip|bdrip|dvdrip|hdrip|hdtv|amzn|dsnp|nf|ddp.*|dd5|eac3|ac3|dts|hdr|hdr10|internal|dubbed|dual|multi|x264|x265|h264|h265|hevc|10bit|aac.*|remastered|repack|extended|proper)$`)
	splitRE = regexp.MustCompile(`[\s._()\[\]]+`)
)

// ParseName gets a title and year out of a file name such as
// "The.Example.Movie.2024.1080p.WEB.x265.mkv".
func ParseName(path string) (string, int) {
	base := strings.TrimSuffix(filepath.Base(strings.TrimPrefix(path, "drive:")), filepath.Ext(path))
	words := strings.FieldsFunc(splitRE.ReplaceAllString(base, " "), func(r rune) bool { return r == ' ' })
	year, end := 0, len(words)
	for i, w := range words {
		if junkRE.MatchString(w) {
			end = min(end, i)
			break
		}
		// The last year before the format words counts: a title may start with one.
		if i > 0 && yearRE.MatchString(w) {
			year, _ = strconv.Atoi(w)
			end = i
		}
	}
	if end == 0 {
		end = len(words)
	}
	return strings.Trim(strings.Join(words[:end], " "), " -"), year
}

type probe struct {
	Streams []struct {
		Index     int               `json:"index"`
		Type      string            `json:"codec_type"`
		Codec     string            `json:"codec_name"`
		Width     int               `json:"width"`
		Height    int               `json:"height"`
		PixFmt    string            `json:"pix_fmt"`
		Rate      string            `json:"avg_frame_rate"`
		Level     int               `json:"level"`
		Transfer  string            `json:"color_transfer"`
		Channels  int               `json:"channels"`
		StartTime string            `json:"start_time"`
		Tags      map[string]string `json:"tags"`
		Disp      map[string]int    `json:"disposition"`
	} `json:"streams"`
	Format struct {
		Name     string `json:"format_name"`
		Duration string `json:"duration"`
	} `json:"format"`
}

// Probe reads a movie's details.
func Probe(ctx context.Context, path string) (*Movie, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	m := &Movie{Path: path, Size: st.Size(), Modified: st.ModTime().Unix()}
	if err := m.probe(ctx); err != nil {
		return nil, err
	}
	m.Subs = append(sidecars(path), m.Subs...)
	return m, nil
}

// ProbeRemote is Probe for a movie that is not on this computer. names are the
// subtitle files that may belong to it, with the times they were changed.
func ProbeRemote(ctx context.Context, path string, size, modified int64, names map[string]int64, url func(string) string) (*Movie, error) {
	m := &Movie{Path: path, Size: size, Modified: modified, Remote: true, URL: url}
	if err := m.probe(ctx); err != nil {
		return nil, err
	}
	m.SetSidecars(names)
	return m, nil
}

func (m *Movie) probe(ctx context.Context) error {
	path := m.Path
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe", append([]string{"-v", "error", "-show_streams", "-show_format", "-of", "json"}, m.input(path)...)...).Output()
	if err != nil {
		return fmt.Errorf("ffprobe %s: %w", filepath.Base(path), err)
	}
	var p probe
	if err := json.Unmarshal(out, &p); err != nil {
		return err
	}
	m.ID, m.Subs = ID(path), []Subtitle{}
	m.SetName()
	m.Duration, _ = strconv.ParseFloat(p.Format.Duration, 64)
	video, audio, direct := false, false, strings.Contains(p.Format.Name, "mp4")
	var vStart, aStart float64
	for _, s := range p.Streams {
		start, _ := strconv.ParseFloat(s.StartTime, 64)
		switch s.Type {
		case "video":
			if video || s.Disp["attached_pic"] == 1 {
				continue
			}
			video, vStart = true, start
			m.Width, m.Height = s.Width, s.Height
			if a, b, ok := strings.Cut(s.Rate, "/"); ok {
				n, _ := strconv.ParseFloat(a, 64)
				if d, _ := strconv.ParseFloat(b, 64); d > 0 {
					m.FPS = n / d
				}
			}
			m.HDR = s.Transfer == "smpte2084" || s.Transfer == "arib-std-b67"
			// Tested on the Philips TV: 8-bit H.264 and HEVC play, 10-bit HEVC does not.
			direct = direct && (s.Codec == "h264" && s.Level <= 51 || s.Codec == "hevc") && (s.PixFmt == "yuv420p" || s.PixFmt == "yuvj420p")
		case "audio":
			if audio {
				continue
			}
			audio, aStart = true, start
			direct = direct && (s.Codec == "aac" || s.Codec == "mp3") && s.Channels <= 2
		case "subtitle":
			switch s.Codec {
			case "subrip", "ass", "ssa", "mov_text", "webvtt", "text":
				label := languageName(s.Tags["language"])
				if t := s.Tags["title"]; t != "" {
					label += " (" + t + ")"
				}
				m.Subs = append(m.Subs, Subtitle{Label: label, Language: s.Tags["language"], Stream: s.Index})
			}
		}
	}
	if !video {
		return fmt.Errorf("%s has no video", filepath.Base(path))
	}
	// Players differ in how they honour late-starting tracks; converting evens them out.
	if d := vStart - aStart; audio && (d > 0.02 || d < -0.02) {
		direct = false
	}
	m.Direct = direct
	return nil
}

// RefreshSidecars looks again for subtitle files next to a local movie.
func (m *Movie) RefreshSidecars() { m.setSidecars(sidecars(m.Path)) }

// SetSidecars picks a remote movie's subtitle files out of names.
func (m *Movie) SetSidecars(names map[string]int64) { m.setSidecars(matchSidecars(m.Path, names)) }

func (m *Movie) setSidecars(subs []Subtitle) {
	for _, s := range m.Subs {
		if s.Path == "" {
			subs = append(subs, s)
		}
	}
	m.Subs = subs
}

func sidecars(path string) []Subtitle {
	names := map[string]int64{}
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if i, err := e.Info(); err == nil {
			names[filepath.Join(filepath.Dir(path), e.Name())] = i.ModTime().Unix()
		}
	}
	return matchSidecars(path, names)
}

func matchSidecars(path string, names map[string]int64) []Subtitle {
	out := []Subtitle{}
	stem := strings.ToLower(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	for p, changed := range names {
		n := strings.ToLower(filepath.Base(p))
		if x := filepath.Ext(n); (x == ".srt" || x == ".vtt" || x == ".ass") && filepath.Dir(p) == filepath.Dir(path) &&
			len(n) > len(stem) && strings.HasPrefix(n, stem) && strings.ContainsRune(".-_ ([", rune(n[len(stem)])) {
			label := strings.Trim(strings.TrimSuffix(n[len(stem):], x), " .-_")
			if label == "" {
				label = "Subtitle file"
			} else {
				label = languageName(label)
			}
			out = append(out, Subtitle{Label: label, Path: p, Modified: changed})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

var languages = map[string]string{"eng": "English", "en": "English", "may": "Malay", "msa": "Malay", "ms": "Malay", "ind": "Indonesian", "chi": "Chinese", "zho": "Chinese", "jpn": "Japanese", "kor": "Korean", "tam": "Tamil", "hin": "Hindi", "ara": "Arabic", "fre": "French", "fra": "French", "ger": "German", "deu": "German", "spa": "Spanish", "por": "Portuguese", "ita": "Italian", "dut": "Dutch", "nld": "Dutch", "rus": "Russian", "ukr": "Ukrainian", "pol": "Polish", "tur": "Turkish", "swe": "Swedish", "dan": "Danish", "fin": "Finnish", "nno": "Norwegian", "nor": "Norwegian", "nob": "Norwegian", "gre": "Greek", "ell": "Greek", "cze": "Czech", "ces": "Czech", "hun": "Hungarian", "rum": "Romanian", "ron": "Romanian", "bul": "Bulgarian", "hrv": "Croatian", "est": "Estonian", "lav": "Latvian", "lit": "Lithuanian", "ice": "Icelandic", "isl": "Icelandic", "tha": "Thai", "vie": "Vietnamese"}

func languageName(code string) string {
	if n := languages[strings.ToLower(code)]; n != "" {
		return n
	}
	if code == "" || code == "und" {
		return "Unknown language"
	}
	return code
}

// Args builds the ffmpeg command that converts m, from start seconds on, to one
// MP4 stream the TV can play. syncMS moves the sound: above 0 is later. width is
// the widest picture to send.
//
// Sound and picture stay together because both come from one input cut at the
// same point and aresample pads or trims the sound to the clock of the picture.
// start should come from OnFrame. The TV does not start streams written with
// delay_moov.
func Args(m *Movie, start float64, syncMS, width int) []string {
	a := []string{"-nostdin", "-v", "error"}
	a = append(a, encode(m, start, float64(syncMS)/1000, width, "-hwaccel", "videotoolbox")...)
	return append(a, "-movflags", "frag_keyframe+empty_moov+default_base_moof", "-f", "mp4", "pipe:1")
}

func encode(m *Movie, start, sync float64, width int, in ...string) []string {
	a := append([]string{}, in...)
	if start > 0 {
		a = append(a, "-ss", seconds(start))
	}
	vf := "format=yuv420p"
	if m.HDR {
		// Map the colours in hardware, then bring the picture back as 8-bit.
		a = append(a, "-hwaccel_output_format", "videotoolbox_vld")
		vf = "scale_vt=color_matrix=bt709:color_primaries=bt709:color_transfer=bt709,hwdownload,format=p010le,format=yuv420p"
	}
	width = min(width, m.Width)
	if width < m.Width {
		vf = strings.TrimSuffix(vf, "format=yuv420p") + fmt.Sprintf("scale=%d:-2:flags=bicubic,format=yuv420p", width)
	}
	af := "aresample=48000:async=1000:first_pts=0"
	if sync > 0 {
		af += fmt.Sprintf(",adelay=%.3f:all=1", sync*1000)
	} else if sync < 0 {
		af += fmt.Sprintf(",atrim=start=%.6f,asetpts=PTS-STARTPTS", -sync)
	}
	rate := "4M"
	switch {
	case width > 2000:
		rate = "12M"
	case width > 1300:
		rate = "8M"
	}
	return append(append(a, m.input(m.Path)...), "-map", "0:V:0", "-map", "0:a:0?", "-sn", "-dn", "-map_chapters", "-1",
		"-vf", vf, "-c:v", "hevc_videotoolbox", "-b:v", rate, "-tag:v", "hvc1", "-g", "48",
		"-af", af, "-c:a", "aac", "-ac", "2", "-b:a", "224k", "-max_muxing_queue_size", "4096")
}

// PreparedPath is where the converted copy of m belongs.
func PreparedPath(m *Movie, dir string, width int) string {
	return filepath.Join(dir, fmt.Sprintf("%s-%d-%d.mp4", m.ID, m.Modified, min(width, m.Width)))
}

// Prepare converts the whole movie to a file, which the TV's remote can seek in
// freely. progress gets the seconds done so far.
func Prepare(ctx context.Context, m *Movie, dir string, width int, started func(*os.Process), progress func(float64)) error {
	out := PreparedPath(m, dir, width)
	part := strings.TrimSuffix(out, ".mp4") + ".part"
	a := append([]string{"-nostdin", "-v", "error", "-y", "-progress", "pipe:1", "-nostats"}, encode(m, 0, 0, width, "-hwaccel", "videotoolbox")...)
	cmd := exec.CommandContext(ctx, "nice", append([]string{"-n", "15", "ffmpeg"}, append(a, "-movflags", "+faststart", "-f", "mp4", part)...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	started(cmd.Process)
	for sc := bufio.NewScanner(pipe); sc.Scan(); {
		if v, ok := strings.CutPrefix(sc.Text(), "out_time_us="); ok {
			if us, err := strconv.ParseFloat(v, 64); err == nil {
				progress(us / 1e6)
			}
		}
	}
	if err := cmd.Wait(); err != nil {
		os.Remove(part)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("ffmpeg: %w: %s", err, clean(stderr.String()))
	}
	return os.Rename(part, out)
}

// OnFrame moves t to the nearest frame. A stream cut between two frames would
// have its picture shifted to the even frame grid, away from the sound.
func (m *Movie) OnFrame(t float64) float64 {
	if m.FPS <= 0 {
		return t
	}
	return math.Round(t*m.FPS) / m.FPS
}

var passwordRE = regexp.MustCompile(`//[^/@\s]+@`)

// clean takes the password out of addresses in ffmpeg's messages.
func clean(s string) string { return passwordRE.ReplaceAllString(strings.TrimSpace(s), "//") }

func seconds(s float64) string { return strconv.FormatFloat(s, 'f', 3, 64) }

// Convert writes the converted movie to w until it ends or ctx does.
func Convert(ctx context.Context, w io.Writer, m *Movie, start float64, syncMS, width int) error {
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, "ffmpeg", Args(m, start, syncMS, width)...)
	cmd.Stdout, cmd.Stderr = w, &stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("ffmpeg: %w: %s", err, clean(stderr.String()))
	}
	return nil
}

// VTT returns a subtitle as WebVTT, keeping a copy in cacheDir because reading
// one out of a big movie means reading the whole file.
func VTT(ctx context.Context, m *Movie, s Subtitle, cacheDir string) ([]byte, error) {
	path, stream := m.Path, fmt.Sprintf("0:%d", s.Stream)
	if s.Path != "" {
		path, stream = s.Path, "0:0"
	}
	cached := filepath.Join(cacheDir, subName(m, s))
	if b, err := os.ReadFile(cached); err == nil {
		return b, nil
	}
	b, err := exec.CommandContext(ctx, "ffmpeg", append(append([]string{"-nostdin", "-v", "error"}, m.input(path)...), "-map", stream, "-f", "webvtt", "pipe:1")...).Output()
	if err != nil {
		return nil, fmt.Errorf("could not read the subtitles: %w", err)
	}
	return b, writeFile(cached, b)
}

func subName(m *Movie, s Subtitle) string {
	if s.Path == "" {
		return fmt.Sprintf("%s-%d-%d.vtt", m.ID, m.Modified, s.Stream)
	}
	return fmt.Sprintf("%s-%d.vtt", ID(s.Path), s.Modified)
}

// QuickVTT reports whether a subtitle can be had without reading a whole movie
// over the internet.
func QuickVTT(m *Movie, s Subtitle, cacheDir string) bool {
	if !m.Remote || s.Path != "" {
		return true
	}
	_, err := os.Stat(filepath.Join(cacheDir, subName(m, s)))
	return err == nil
}

// WarmVTT reads all subtitles inside the movie in one pass over the file, so
// that choosing one later takes no time.
func WarmVTT(ctx context.Context, m *Movie, cacheDir string) error {
	tmp, err := os.MkdirTemp(cacheDir, "subs-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	a := append([]string{"-n", "15", "ffmpeg", "-nostdin", "-v", "error"}, m.input(m.Path)...)
	names := []string{}
	for _, s := range m.Subs {
		if s.Path != "" {
			continue
		}
		name := subName(m, s)
		if _, err := os.Stat(filepath.Join(cacheDir, name)); err == nil {
			continue
		}
		names = append(names, name)
		a = append(a, "-map", fmt.Sprintf("0:%d", s.Stream), "-f", "webvtt", filepath.Join(tmp, name))
	}
	if len(names) == 0 {
		return nil
	}
	if b, err := exec.CommandContext(ctx, "nice", a...).CombinedOutput(); err != nil {
		return fmt.Errorf("could not read the subtitles of %s: %w: %s", m.Title, err, clean(string(b)))
	}
	for _, n := range names {
		if err := os.Rename(filepath.Join(tmp, n), filepath.Join(cacheDir, n)); err != nil {
			return err
		}
	}
	return nil
}

var cueRE = regexp.MustCompile(`(?m)^((?:\d+:)?\d\d:\d\d\.\d{3}) --> ((?:\d+:)?\d\d:\d\d\.\d{3})(.*)$`)

// Shift moves WebVTT cues earlier by offset seconds and drops those already over.
func Shift(vtt []byte, offset float64) []byte {
	var out strings.Builder
	out.WriteString("WEBVTT\n\n")
	for _, block := range strings.Split(strings.ReplaceAll(string(vtt), "\r\n", "\n"), "\n\n") {
		m := cueRE.FindStringSubmatchIndex(block)
		if m == nil {
			continue
		}
		from, to := clock(block[m[2]:m[3]])-offset, clock(block[m[4]:m[5]])-offset
		if to <= 0 {
			continue
		}
		fmt.Fprintf(&out, "%s --> %s%s%s\n\n", stamp(max(from, 0)), stamp(to), block[m[6]:m[7]], strings.TrimRight(block[m[1]:], "\n"))
	}
	return []byte(out.String())
}

func clock(s string) float64 {
	t := 0.0
	for _, p := range strings.Split(s, ":") {
		v, _ := strconv.ParseFloat(p, 64)
		t = t*60 + v
	}
	return t
}

func stamp(t float64) string {
	ms := int64(t*1000 + 0.5)
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}

// ArtPath is where Art keeps its picture.
func ArtPath(m *Movie, cacheDir string) string {
	return filepath.Join(cacheDir, fmt.Sprintf("%s-%d.jpg", m.ID, m.Modified))
}

// Art saves a still from the movie as a JPEG and returns its path.
func Art(ctx context.Context, m *Movie, cacheDir string) (string, error) {
	out := ArtPath(m, cacheDir)
	if _, err := os.Stat(out); err == nil {
		return out, nil
	}
	tmp := out + ".tmp.jpg"
	vf := "thumbnail=n=72,scale=1920:-2"
	a := append([]string{"-nostdin", "-v", "error", "-y", "-hwaccel", "videotoolbox", "-ss", seconds(m.Duration * 0.27)}, m.input(m.Path)...)
	b, err := exec.CommandContext(ctx, "ffmpeg", append(a, "-map", "0:V:0", "-vf", vf, "-frames:v", "1", "-q:v", "3", tmp)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("could not make a picture: %w: %s", err, clean(string(b)))
	}
	return out, os.Rename(tmp, out)
}

func writeFile(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
