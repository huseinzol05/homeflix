// castprobe reports which files a Cast TV accepts: it serves a folder, loads
// each named file for a few seconds and prints what the player did.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"path"
	"strings"
	"time"

	"homeflix/cast"
)

func main() {
	tv := flag.String("tv", "", "TV address, for example 192.168.1.6:8009")
	dir := flag.String("dir", ".", "folder to serve")
	hold := flag.Duration("hold", 6*time.Second, "how long to play each file")
	verbose := flag.Bool("v", false, "print the TV's requests and raw refusals")
	fresh := flag.Bool("fresh", false, "restart the TV's player before each file")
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
	fs := http.FileServer(http.Dir(*dir))
	began := time.Now()
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		at := time.Since(began)
		cw := &counter{ResponseWriter: w}
		fs.ServeHTTP(cw, r)
		if *verbose {
			fmt.Printf("  %5.1fs %s %s range=%q -> %d, %d bytes in %.1fs\n", at.Seconds(), r.Method, r.URL.Path, r.Header.Get("Range"), cw.code, cw.n, time.Since(began).Seconds()-at.Seconds())
		}
	}))
	types := map[string]string{".mp4": "video/mp4", ".mkv": "video/x-matroska", ".m3u8": "application/x-mpegurl", ".webm": "video/webm"}
	for _, f := range flag.Args() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		if *fresh {
			c.Stop(ctx)
		}
		m := cast.Media{URL: "http://" + l.Addr().String() + "/" + f, ContentType: types[path.Ext(f)], Title: f}
		if strings.HasSuffix(f, ".m3u8") {
			m.HLSVideoFormat = "fmp4"
		}
		err := c.Load(ctx, m)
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
