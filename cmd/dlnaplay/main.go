// dlnaplay plays a file as it is in the TV's own player and measures how evenly
// it runs. It exits with an error when the TV does not start playing.
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/huseinzol05/homeflix/dlna"
	"github.com/huseinzol05/homeflix/media"
)

func main() {
	tv := flag.String("tv", "", "the TV's description, for example http://192.168.1.20:49153/nmrDescription.xml")
	start := flag.Float64("start", 0, "start, in seconds")
	flag.Parse()
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	ctx := context.Background()
	path := flag.Arg(0)
	m, err := media.Probe(ctx, path)
	check(err)
	r, err := dlna.Open(ctx, *tv)
	check(err)
	u, err := url.Parse(*tv)
	check(err)
	c, err := net.Dial("udp", u.Host)
	check(err)
	ip := c.LocalAddr().(*net.UDPAddr).IP.String()
	c.Close()
	l, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	check(err)
	ext := filepath.Ext(path)
	types := map[string]string{".mkv": "video/x-matroska", ".mp4": "video/mp4"}
	requests := 0
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path != "/movie"+ext {
			http.NotFound(w, q)
			return
		}
		if requests++; requests <= 12 {
			log.Printf("TV: %s range %q agent %q", q.Method, q.Header.Get("Range"), q.UserAgent())
		}
		w.Header().Set("Content-Type", types[ext])
		w.Header().Set("transferMode.dlna.org", "Streaming")
		w.Header().Set("contentFeatures.dlna.org", dlna.Features)
		http.ServeFile(w, q, path)
	}))
	r.Stop(ctx)
	check(r.Load(ctx, "http://"+l.Addr().String()+"/movie"+ext, types[ext], m.Title, m.Size, m.Duration))
	check(r.Play(ctx))
	playing := false
	for i := 0; i < 40 && !playing; i++ {
		time.Sleep(500 * time.Millisecond)
		s, err := r.State(ctx)
		at, _, _ := r.Position(ctx)
		if i%4 == 0 {
			log.Printf("state %s at %.0fs %v", s, at, err)
		}
		playing = s == "PLAYING" && at > 0
		if i > 10 && s == "STOPPED" {
			break
		}
	}
	if !playing {
		r.Stop(ctx)
		log.Print("the TV did not start")
		os.Exit(2)
	}
	if *start > 0 {
		log.Printf("seek to %.0fs: %v", *start, r.Seek(ctx, *start))
		time.Sleep(3 * time.Second)
	}
	// The clock has whole seconds, so time the moments when it ticks.
	last, began, first, prev := -1.0, time.Time{}, 0.0, time.Time{}
	worst, idle := 0.0, 0
	for i := 0; ; i++ {
		time.Sleep(60 * time.Millisecond)
		at, _, err := r.Position(ctx)
		now := time.Now()
		if err == nil && at != last {
			if last >= 0 && at == last+1 {
				if began.IsZero() {
					began, first = now, at
				} else {
					worst = max(worst, now.Sub(prev).Seconds())
				}
				if n := int(at - first); n > 0 && n%30 == 0 {
					lost := now.Sub(began).Seconds() - (at - first)
					log.Printf("at %.0fs: %.0f ms lost over %.0fs, longest second %.0f ms", at, lost*1000, at-first, worst*1000)
				}
			} else if last >= 0 {
				log.Printf("jumped from %.0fs to %.0fs", last, at)
				began, worst = time.Time{}, 0
			}
			last, prev = at, now
		}
		if i%30 == 0 {
			s, err := r.State(ctx)
			if err == nil && s != "PLAYING" {
				log.Printf("state %s at %.0fs", s, last)
				began, worst = time.Time{}, 0
			}
			if s == "STOPPED" || s == "NO_MEDIA_PRESENT" {
				if idle++; idle > 3 {
					return
				}
			} else {
				idle = 0
			}
		}
	}
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
