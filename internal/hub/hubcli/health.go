package hubcli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/settings"
)

// runHealth is the health check of the image, which has no other HTTP client.
func runHealth(args []string, stderr io.Writer) int {
	if code, ok := parse(flag.NewFlagSet("health", flag.ContinueOnError), args, 0, stderr); !ok {
		return code
	}
	addr, err := settings.Listen(os.Getenv)
	if err == nil {
		err = checkHealth(addr)
	}
	if err != nil {
		return fail(stderr, err)
	}
	return 0
}

func checkHealth(listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	// Without the proxies of the environment, which cannot reach this machine.
	c := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{}}
	resp, err := c.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return errors.New("the hub does not answer")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the hub answers with status %d", resp.StatusCode)
	}
	return nil
}
