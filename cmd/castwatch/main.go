// castwatch measures how smoothly a Cast TV is playing, without touching the
// movie.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/huseinzol05/homeflix/cast"
)

func main() {
	tv := flag.String("tv", "", "TV address, for example 192.168.1.20:8009")
	length := flag.Duration("for", 45*time.Second, "how long to watch")
	flag.Parse()
	c, err := cast.Dial(context.Background(), *tv)
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()
	out, err := c.Smoothness(context.Background(), *length)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(out)
}
