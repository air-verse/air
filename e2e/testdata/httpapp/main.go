package main

import (
	"fmt"
	"net/http"
	"os"
)

const msg = "v1"

// message lets tests override the response through the environment.
func message() string {
	if v := os.Getenv("APP_MSG"); v != "" {
		return v
	}
	return msg
}

func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, message()) })
	fmt.Println("httpapp: listening")
	if err := http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"), nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
