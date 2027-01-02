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
	Channels int        `json:"-"` // of the sound; 6 for 5.1
	Effects  int        `json:"-"` // dB to add to the effects of surround sound
	Sounds   []Sound    `json:"sounds"`
	Sound    int        `json:"-"`      // which of them to play
	Rate     string     `json:"-"`      // FPS as ffmpeg writes it, such as 24000/1001
	Direct   bool       `json:"direct"` // the TV can play the file as it is
	Web      bool       `json:"web"`    // and so can any browser
	Subs     []Subtitle `json:"subs"`
	Remote   bool       `json:"remote"` // in a cloud folder, so reading all of it is slow
}

// Sound is one sound track of a movie.
type Sound struct {
	Label    string `json:"label"`
	Language string `json:"language"`
	Stream   int    `json:"stream"` // stream index in the movie
	Channels int    `json:"-"`
	Extra    bool   `json:"-"` // a commentary or the like, which nobody wants unasked
}

var extraRE = regexp.MustCompile(`(?i)comment|descri`)

// WithSound is m with another of its sound tracks. Players take the first one
// of a file by themselves, so for the others the movie has to be converted.
func (m *Movie) WithSound(i int) *Movie {
	c := *m
	if i > 0 && i < len(m.Sounds) {
		c.Sound, c.Channels, c.Direct, c.Web = i, m.Sounds[i].Channels, false, false
	}
	return &c
}

// input is the ffmpeg arguments that open path.
func input(path string) []string { return []string{"-i", "file:" + path} }

// Subtitle is a text track inside the movie, or a file next to it.
type Subtitle struct {
	Label    string `json:"label"`
	Language string `json:"language"`
	Stream   int    `json:"stream"` // stream index in the movie, when Path is empty
	Path     string `json:"path"`
	Modified int64  `json:"modified"` // of the file at Path
}

// IsVideo and IsSubtitle go by the ending of the name.
func IsVideo(name string) bool { return extensions[strings.ToLower(filepath.Ext(name))] }

func IsSubtitle(name string) bool {
	x := strings.ToLower(filepath.Ext(name))
	return x == ".srt" || x == ".vtt" || x == ".ass"
}

// InCloud reports whether macOS fetches the file from a service such as Google
// Drive when it is read.
func InCloud(path string) bool { return strings.Contains(path, "/Library/CloudStorage/") }

// DriveFolders are the top folders of Google's Drive app, one for each account.
func DriveFolders(home string) []string {
	out, _ := filepath.Glob(filepath.Join(home, "Library/CloudStorage/GoogleDrive-*"))
	return out
}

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
				if p != root && (strings.HasPrefix(name, ".") || strings.HasSuffix(name, "library") || name == "node_modules" || depth > 7) {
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
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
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
	m := &Movie{Path: path, Size: st.Size(), Modified: st.ModTime().Unix(), Remote: InCloud(path)}
	if err := m.probe(ctx); err != nil {
		return nil, err
	}
	m.Subs = append(sidecars(path), m.Subs...)
	return m, nil
}

func (m *Movie) probe(ctx context.Context) error {
	path := m.Path
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe", append([]string{"-v", "error", "-show_streams", "-show_format", "-of", "json"}, input(path)...)...).Output()
	if err != nil {
		return fmt.Errorf("ffprobe %s: %w", filepath.Base(path), err)
	}
	var p probe
	if err := json.Unmarshal(out, &p); err != nil {
		return err
	}
	m.ID, m.Subs, m.Sounds = ID(path), []Subtitle{}, []Sound{}
	m.SetName()
	m.Duration, _ = strconv.ParseFloat(p.Format.Duration, 64)
	video, audio, direct := false, false, strings.Contains(p.Format.Name, "mp4")
	web := direct                       // the two do not depend on each other below: either track can come first
	firstDefault, other := false, false // a sound track after the first is the default one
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
					m.FPS, m.Rate = n/d, s.Rate
				}
			}
			m.HDR = s.Transfer == "smpte2084" || s.Transfer == "arib-std-b67"
			// Tested on the Philips TV: 8-bit H.264 and HEVC play, 10-bit HEVC does not.
			plain := s.PixFmt == "yuv420p" || s.PixFmt == "yuvj420p"
			h264 := s.Codec == "h264" && s.Level <= 51
			direct = direct && plain && (h264 || s.Codec == "hevc")
			web = web && plain && h264
		case "audio":
			title := s.Tags["title"]
			label := LanguageName(s.Tags["language"])
			if label == LanguageName("") {
				label = fmt.Sprintf("Sound track %d", len(m.Sounds)+1)
			}
			if title != "" {
				label += " (" + title + ")"
			} else if s.Channels == 6 || s.Channels == 8 {
				label += fmt.Sprintf(" %d.1", s.Channels-1)
			}
			for _, o := range m.Sounds {
				if o.Label == label {
					label += fmt.Sprintf(", track %d", len(m.Sounds)+1)
					break
				}
			}
			m.Sounds = append(m.Sounds, Sound{Label: label, Language: s.Tags["language"], Stream: s.Index, Channels: s.Channels,
				Extra: extraRE.MatchString(title) || s.Disp["comment"] == 1 || s.Disp["visual_impaired"] == 1})
			if audio {
				other = other || s.Disp["default"] == 1 && !firstDefault
				continue
			}
			audio, aStart, m.Channels = true, start, s.Channels
			firstDefault = s.Disp["default"] == 1
			web = web && (s.Codec == "aac" || s.Codec == "mp3") // browsers mix surround sound down
			direct = direct && (s.Codec == "aac" || s.Codec == "mp3") && s.Channels <= 2
		case "subtitle":
			switch s.Codec {
			case "subrip", "ass", "ssa", "mov_text", "webvtt", "text":
				label := LanguageName(s.Tags["language"])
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
	if other { // players would take that one
		direct, web = false, false
	}
	// Players differ in how they honour late-starting tracks; converting evens them out.
	if d := vStart - aStart; audio && (d > 0.02 || d < -0.02) {
		direct, web = false, false
	}
	m.Direct, m.Web = direct, web
	return nil
}

// RefreshSidecars looks again for subtitle files next to a local movie.
func (m *Movie) RefreshSidecars() { m.setSidecars(sidecars(m.Path)) }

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
				label = LanguageName(label)
			}
			out = append(out, Subtitle{Label: label, Path: p, Modified: changed})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

var languages = map[string]string{"eng": "English", "en": "English", "may": "Malay", "msa": "Malay", "ms": "Malay", "ind": "Indonesian", "chi": "Chinese", "zho": "Chinese", "jpn": "Japanese", "kor": "Korean", "tam": "Tamil", "hin": "Hindi", "ara": "Arabic", "fre": "French", "fra": "French", "ger": "German", "deu": "German", "spa": "Spanish", "por": "Portuguese", "ita": "Italian", "dut": "Dutch", "nld": "Dutch", "rus": "Russian", "ukr": "Ukrainian", "pol": "Polish", "tur": "Turkish", "swe": "Swedish", "dan": "Danish", "fin": "Finnish", "nno": "Norwegian", "nor": "Norwegian", "nob": "Norwegian", "gre": "Greek", "ell": "Greek", "cze": "Czech", "ces": "Czech", "hun": "Hungarian", "rum": "Romanian", "ron": "Romanian", "bul": "Bulgarian", "hrv": "Croatian", "est": "Estonian", "lav": "Latvian", "lit": "Lithuanian", "ice": "Icelandic", "isl": "Icelandic", "tha": "Thai", "vie": "Vietnamese"}

// LanguageName is the English name of a language code, or the code itself.
func LanguageName(code string) string {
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

func bitRate(width int) int {
	switch {
	case width > 2000:
		return 12_000_000
	case width > 1300:
		return 8_000_000
	}
	return 4_000_000
}

// surround mixes 5.1 and the like down to stereo. Such sound is made for a
// cinema, with effects far below and sometimes far above the voices. At home one
// is always too loud or too quiet, so both are evened out and the effects end up
// about as loud as the voices. That happens apart, before they are mixed: together,
// the effects would sink each time somebody speaks. Every layout becomes 5.1
// first, where a speaker that it does not have is silent.
//
// The limiter keeps loud moments from distorting. Nothing here adds a delay, and
// all of it forgets what was before within a second or so, so that pieces of
// different conversions fit together.
const surround = ":ochl=5.1:osf=fltp,asplit[voices][effects];" +
	"[voices]pan=stereo|c0=0.707*FC|c1=0.707*FC," +
	"acompressor=threshold=-36dB:ratio=2.5:attack=15:release=300:knee=6:detection=rms:link=maximum,volume=15dB[v];" +
	"[effects]pan=stereo|c0=FL+BL+0.7*LFE|c1=FR+BR+0.7*LFE," +
	"acompressor=threshold=-50dB:ratio=2.5:attack=30:release=800:knee=6:detection=rms:link=maximum,volume=%ddB[e];" +
	"[v][e]amix=inputs=2:normalize=0,alimiter=limit=0.9:level=0:attack=5:release=80:latency=1"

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
	if m.Channels > 2 {
		af += fmt.Sprintf(surround, 30+m.Effects)
	}
	if sync > 0 {
		af += fmt.Sprintf(",adelay=%.3f:all=1", sync*1000)
	} else if sync < 0 {
		af += fmt.Sprintf(",atrim=start=%.6f,asetpts=PTS-STARTPTS", -sync)
	}
	return append(append(a, input(m.Path)...), "-map", "0:V:0", "-map", fmt.Sprintf("0:a:%d?", m.Sound), "-sn", "-dn", "-map_chapters", "-1",
		"-vf", vf, "-c:v", "hevc_videotoolbox", "-b:v", strconv.Itoa(bitRate(width)), "-tag:v", "hvc1", "-g", "48",
		"-af", af, "-c:a", "aac", "-ac", "2", "-b:a", "224k", "-max_muxing_queue_size", "4096")
}

// WithEffects is m with the effects of its surround sound louder by some dB.
func (m *Movie) WithEffects(dB int) *Movie {
	c := *m
	c.Effects = dB
	return &c
}

// PreparedPath is where the converted copy of m belongs.
func PreparedPath(m *Movie, dir string, width int) string {
	sound := ""
	if m.Channels > 2 { // copies from before the sound was evened out do not count
		sound = "-even2"
	}
	if m.Sound > 0 {
		sound = fmt.Sprintf("-a%d", m.Sound) + sound
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%d-%d%s.mp4", m.ID, m.Modified, min(width, m.Width), sound))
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
		return fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if plain, ok := strings.CutSuffix(out, "-even2.mp4"); ok {
		os.Remove(plain + ".mp4") // with the sound of earlier versions
		os.Remove(plain + "-even.mp4")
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

func seconds(s float64) string { return strconv.FormatFloat(s, 'f', 3, 64) }

// Convert writes the converted movie to w until it ends or ctx does.
func Convert(ctx context.Context, w io.Writer, m *Movie, start float64, syncMS, width int) error {
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, "ffmpeg", Args(m, start, syncMS, width)...)
	cmd.Stdout, cmd.Stderr = &lengthWriter{w: w, seconds: m.Duration - start}, &stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(stderr.String()))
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
	b, err := exec.CommandContext(ctx, "ffmpeg", append(append([]string{"-nostdin", "-v", "error"}, input(path)...), "-map", stream, "-f", "webvtt", "pipe:1")...).Output()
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
	a := append([]string{"-n", "15", "ffmpeg", "-nostdin", "-v", "error"}, input(m.Path)...)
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
		return fmt.Errorf("could not read the subtitles of %s: %w: %s", m.Title, err, strings.TrimSpace(string(b)))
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
	a := append([]string{"-nostdin", "-v", "error", "-y", "-hwaccel", "videotoolbox", "-ss", seconds(m.Duration * 0.27)}, input(m.Path)...)
	b, err := exec.CommandContext(ctx, "ffmpeg", append(a, "-map", "0:V:0", "-vf", vf, "-frames:v", "1", "-q:v", "3", tmp)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("could not make a picture: %w: %s", err, strings.TrimSpace(string(b)))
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
