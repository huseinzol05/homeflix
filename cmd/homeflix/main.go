// homeflix plays the movies on this Mac on a TV with Chromecast built in.
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/huseinzol05/homeflix/app"
)

func main() {
	port := flag.Int("port", 8484, "port of the page")
	open := flag.Bool("open", true, "open the page in the browser")
	flag.BoolVar(&app.Verbose, "v", false, "log what the TV asks for")
	flag.Parse()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			log.Fatalf("%s is missing: brew install ffmpeg", tool)
		}
	}
	url := fmt.Sprintf("http://localhost:%d", *port)
	show := func() {
		if *open {
			exec.Command("open", url).Run()
		}
	}
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		if r, e := http.Get(url + "/api/state"); e == nil && r.StatusCode == 200 {
			fmt.Println("Homeflix is already running at", url)
			show()
			os.Exit(0)
		}
		log.Fatal(err)
	}
	a, err := app.New()
	if err != nil {
		log.Fatal(err)
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-stop
		a.Close()
		os.Exit(0)
	}()
	fmt.Println("Homeflix is at", url)
	show()
	log.Fatal((&http.Server{Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second}).Serve(l))
}
