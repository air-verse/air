package main

import (
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"time"
)

const msg = "v1"

// On SIGINT the app waits SHUTDOWN_DELAY_MS, then appends "graceful" to
// MARKER_FILE and exits. Tests use the marker to tell a graceful shutdown
// from a kill.
func main() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() {
		<-sig
		delay, _ := strconv.Atoi(os.Getenv("SHUTDOWN_DELAY_MS"))
		time.Sleep(time.Duration(delay) * time.Millisecond)
		f, err := os.OpenFile(os.Getenv("MARKER_FILE"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintln(f, "graceful")
			f.Close()
		}
		os.Exit(0)
	}()

	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, msg) })
	if err := http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"), nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
