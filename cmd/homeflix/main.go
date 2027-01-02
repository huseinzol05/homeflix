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
	"strconv"
	"syscall"
	"time"

	"github.com/huseinzol05/homeflix/app"
)

func main() {
	host := flag.String("host", "127.0.0.1", "address to listen on; 0.0.0.0 lets other devices on your network in; set a PIN for them on the page")
	port := flag.Int("port", 8484, "port of the page")
	open := flag.Bool("open", true, "open the page in the browser")
	flag.BoolVar(&app.Verbose, "v", false, "log what the TV asks for")
	flag.Parse()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			log.Fatalf("%s is missing: brew install ffmpeg", tool)
		}
	}
	name := "localhost"
	if ip := net.ParseIP(*host); ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() {
		name = *host // it does not answer at localhost then
	}
	url := "http://" + net.JoinHostPort(name, strconv.Itoa(*port))
	show := func() {
		if *open {
			exec.Command("open", url).Run()
		}
	}
	// Ask first: macOS lets 0.0.0.0 and 127.0.0.1 share a port, and then two run.
	quick := http.Client{Timeout: 3 * time.Second}
	if r, err := quick.Get(url + "/api/state"); err == nil && (r.StatusCode == 200 || r.StatusCode == 401) { // 401 asks for the PIN
		fmt.Println("Homeflix is already running at", url)
		fmt.Println("To change its options, stop it first.")
		show()
		return
	}
	network := "tcp"
	if ip := net.ParseIP(*host); ip.To4() != nil {
		network = "tcp4" // or Go takes 0.0.0.0 for IPv6 as well
	}
	l, err := net.Listen(network, net.JoinHostPort(*host, strconv.Itoa(*port)))
	if err != nil {
		log.Fatal(err)
	}
	a, err := app.New()
	if err != nil {
		log.Fatal(err)
	}
	a.Args = []string{"-open=false", "-host", *host, "-port", strconv.Itoa(*port)}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-stop
		a.Close()
		os.Exit(0)
	}()
	fmt.Println("Homeflix is at", url)
	if ip := net.ParseIP(*host); ip != nil && ip.IsUnspecified() {
		addrs, _ := net.InterfaceAddrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
				fmt.Printf("  for other devices: http://%s:%d\n", n.IP, *port)
			}
		}
	}
	show()
	log.Fatal((&http.Server{Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second}).Serve(l))
}
