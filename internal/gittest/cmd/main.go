// Command cmd serves one private git repository over https, for
// deploy/hub/smoke.sh.
//
//	cmd ADDRESS HOST USER TOKEN FILE
//
// The repository is https://HOST/acme/tools.git, with FILE as its
// tools/logs/init.lua. The certificate that a client has to trust gets into
// /tmp/ca.pem. The id of the commit is printed.
package main

import (
	"crypto/tls"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/skromesch/mcplogview-go/internal/gittest"
)

func main() {
	if len(os.Args) != 6 {
		fmt.Fprintln(os.Stderr, "usage: cmd ADDRESS HOST USER TOKEN FILE")
		os.Exit(2)
	}
	addr, host, user, token := os.Args[1], os.Args[2], os.Args[3], os.Args[4]
	text, err := os.ReadFile(os.Args[5])
	check(err)
	root, err := os.MkdirTemp("", "repos")
	check(err)
	check(os.Mkdir(root+"/acme", 0o755))
	commit, err := gittest.Commit(root+"/acme", "tools.git", map[string]string{"README.md": "tools", "tools/logs/init.lua": string(text)})
	check(err)
	h, err := gittest.Handler(root, user, token)
	check(err)
	cert, ca, err := gittest.Certificate(host)
	check(err)
	check(os.WriteFile("/tmp/ca.pem", ca, 0o644))
	fmt.Println("commit", commit)
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
	log.Fatal(srv.ListenAndServeTLS("", ""))
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
