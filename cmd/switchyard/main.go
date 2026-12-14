// Command switchyard runs the feature-flag service, or a
// self-contained demo with -demo.
//
//	switchyard -demo              # synthetic-data demo, then exit
//	switchyard -addr :8080 -data switchyard.json
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/Lleyton20/switchyard/internal/api"
	"github.com/Lleyton20/switchyard/internal/demo"
	"github.com/Lleyton20/switchyard/internal/flags"
)

func main() {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	data := flag.String("data", "switchyard.json", "JSON file for flag + audit persistence (empty = in-memory only)")
	runDemo := flag.Bool("demo", false, "run the synthetic-data demo and exit")
	flag.Parse()

	if *runDemo {
		if err := demo.Run(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "demo:", err)
			os.Exit(1)
		}
		return
	}

	var store *flags.Store
	var err error
	if *data == "" {
		store = flags.NewStore()
		log.Print("switchyard: in-memory store (state will not survive restart)")
	} else {
		store, err = flags.OpenStore(*data)
		if err != nil {
			log.Fatalf("switchyard: %v", err)
		}
		log.Printf("switchyard: loaded %d flags from %s", len(store.List()), *data)
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           api.NewServer(store).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("switchyard: listening on %s", *addr)
	log.Fatal(srv.ListenAndServe())
}
