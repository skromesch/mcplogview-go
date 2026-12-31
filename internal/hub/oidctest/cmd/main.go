// Command cmd runs the OpenID provider for tests, for deploy/hub/smoke.sh. It
// signs everybody in without a question: never run it anywhere else.
//
//	cmd ADDRESS ISSUER
//
// POST /user takes the claims, as JSON, of the person who signs in next.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/oidctest"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: cmd ADDRESS ISSUER")
		os.Exit(2)
	}
	p := oidctest.NewAt(os.Args[2])
	mux := http.NewServeMux()
	mux.Handle("/", p.Handler())
	mux.HandleFunc("POST /user", func(w http.ResponseWriter, r *http.Request) {
		var claims map[string]any
		if err := json.NewDecoder(r.Body).Decode(&claims); err != nil || claims["sub"] == nil {
			http.Error(w, "want a JSON object with sub", http.StatusBadRequest)
			return
		}
		p.User(claims)
	})
	srv := &http.Server{Addr: os.Args[1], Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
