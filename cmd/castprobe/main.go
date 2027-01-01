// castprobe reports which files a Cast TV accepts: it serves a folder, loads
// each named file for a few seconds and prints what the player did.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/huseinzol05/homeflix/cast"
)

func main() {
	tv := flag.String("tv", "", "TV address, for example 192.168.1.20:8009")
	dir := flag.String("dir", ".", "folder to serve")
	hold := flag.Duration("hold", 6*time.Second, "how long to play each file")
	verbose := flag.Bool("v", false, "print the TV's requests and raw refusals")
	fresh := flag.Bool("fresh", false, "restart the TV's player before each file")
	smooth := flag.Duration("smooth", 0, "also measure for this long how evenly each file plays")
	subs := flag.String("subs", "", "WebVTT file to show with each file")
	flag.Parse()
	c, err := cast.Dial(context.Background(), *tv)
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()
	u, err := net.Dial("udp", *tv)
	if err != nil {
		log.Fatal(err)
	}
	ip := u.LocalAddr().(*net.UDPAddr).IP.String()
	u.Close()
	l, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		log.Fatal(err)
	}
	types := map[string]string{".mp4": "video/mp4", ".mkv": "video/x-matroska", ".m3u8": "application/x-mpegurl", ".webm": "video/webm"}
	fs := http.FileServer(http.Dir(*dir))
	began := time.Now()
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		at := time.Since(began)
		cw := &counter{ResponseWriter: w}
		if strings.Contains(r.URL.Path, "frag") { // as a stream that is still being made
			w.Header().Set("Content-Type", types[path.Ext(r.URL.Path)])
			f, err := os.Open(filepath.Join(*dir, path.Base(r.URL.Path)))
			if err == nil {
				io.Copy(struct{ io.Writer }{cw}, f)
				f.Close()
			}
			return
		}
		fs.ServeHTTP(cw, r)
		if *verbose {
			fmt.Printf("  %5.1fs %s %s range=%q -> %d, %d bytes in %.1fs\n", at.Seconds(), r.Method, r.URL.Path, r.Header.Get("Range"), cw.code, cw.n, time.Since(began).Seconds()-at.Seconds())
		}
	}))
	for _, f := range flag.Args() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		if *fresh {
			c.Stop(ctx)
		}
		m := cast.Media{URL: "http://" + l.Addr().String() + "/" + f, ContentType: types[path.Ext(f)], Title: f}
		if strings.HasSuffix(f, ".m3u8") {
			m.HLSVideoFormat = "fmp4"
		}
		if *subs != "" {
			m.Subtitles = []cast.Subtitle{{URL: "http://" + l.Addr().String() + "/" + *subs, Name: "Test", Language: "en"}}
		}
		asked := time.Now()
		err := c.Load(ctx, m)
		loaded := time.Since(asked)
		cancel()
		if *verbose {
			fmt.Printf("  after load: %+v\n", c.Status())
		}
		if err != nil {
			fmt.Printf("%-28s REFUSED  %v\n", f, err)
			var e *cast.Error
			if *verbose && errors.As(err, &e) {
				fmt.Println("  raw:", e.Raw)
			}
			continue
		}
		if *smooth > 0 {
			moving := time.Duration(0)
			for time.Since(asked) < 20*time.Second {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				pos, state, err := c.Position(ctx)
				cancel()
				if err == nil && state == "PLAYING" && pos > 0.05 {
					moving = time.Since(asked) - time.Duration(pos*float64(time.Second))
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			fmt.Printf("== %s: loaded after %.1fs, moving after %.1fs, length %.1fs\n", f, loaded.Seconds(), moving.Seconds(), c.Status().Duration)
			time.Sleep(4 * time.Second)
			out, err := c.Smoothness(context.Background(), *smooth)
			fmt.Print(out)
			fmt.Printf("length now  %.1fs\n", c.Status().Duration)
			if err != nil {
				fmt.Println(err)
			}
			continue
		}
		time.Sleep(*hold)
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		c.Refresh(ctx)
		cancel()
		s := c.Status()
		fmt.Printf("%-28s %s at %.1fs of %.1fs %s\n", f, s.State, s.Time, s.Duration, s.IdleReason)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Stop(ctx)
}

type counter struct {
	http.ResponseWriter
	n    int64
	code int
}

func (c *counter) WriteHeader(code int) { c.code = code; c.ResponseWriter.WriteHeader(code) }
func (c *counter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}
