package hubcli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	stdlog "log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/skromesch/mcplogview-go/internal/buildinfo"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/mcpapi"
	"github.com/skromesch/mcplogview-go/internal/hub/oidc"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/settings"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/hub/web"
	"github.com/skromesch/mcplogview-go/internal/serverlog"
)

const (
	dbFile  = "hub.db"
	logFile = "hub.log"

	logSize    = 10 << 20
	logBackups = 5

	purgeEvery = 24 * time.Hour

	// A stop takes at most 10 s, which is how long Docker waits by default:
	// after streamGrace the open MCP requests end, after requestGrace all
	// others, and after stopLimit the hub ends whatever is still going on.
	streamGrace  = 2 * time.Second
	requestGrace = 5 * time.Second
	stopLimit    = 9 * time.Second
)

func runServe(args []string, stderr io.Writer) int {
	if code, ok := parse(flag.NewFlagSet("serve", flag.ContinueOnError), args, 0, stderr); !ok {
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	set, err := settings.FromEnv(os.Getenv, os.Environ())
	if err != nil {
		return fail(stderr, err)
	}
	// A second signal ends the process at once.
	context.AfterFunc(ctx, stop)
	if err := serve(ctx, set, stderr); err != nil {
		return fail(stderr, err)
	}
	return 0
}

// prepareData makes the data folder and keeps everybody else out of it.
func prepareData(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("the data folder cannot be created: %w", err)
	}
	st, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("the data folder cannot be used: %w", err)
	}
	if st.Mode().Perm() == 0o700 {
		return nil
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("the data folder must belong to the user of the hub (uid %d) and be closed to others (chmod 700): %w", os.Geteuid(), err)
	}
	return nil
}

// serve runs the hub until ctx is done.
func serve(ctx context.Context, set settings.Settings, stderr io.Writer) error {
	if err := prepareData(set.DataDir); err != nil {
		return err
	}
	file, err := serverlog.New(filepath.Join(set.DataDir, logFile), logSize, logBackups)
	if err != nil {
		return err
	}
	log := &hubLog{file: file, console: stderr}
	ln, err := net.Listen("tcp", set.Listen)
	if err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(set.DataDir, dbFile), time.Now)
	if err != nil {
		ln.Close()
		return fmt.Errorf("the database cannot be opened: %w", err)
	}
	log.Note("build " + buildinfo.String())
	n, err := removeStale(set.DataDir)
	if n > 0 {
		log.Note(fmt.Sprintf("removed the files of %d import(s): an import that did not finish leaves copies of ssh keys", n))
	}
	if err != nil {
		log.Error("the files of an import that did not finish could not be removed; they may have ssh keys", err)
	}

	m := project.NewManager(set.DataDir, st, log)
	providers := oidc.New(set.Providers, set.PublicURL)
	providers.Log = log
	pages := web.New(web.Deps{Settings: set, Store: st, Manager: m, OIDC: providers, Log: log})
	streams, endStreams := context.WithCancel(context.Background())
	defer endStreams()
	requests, endRequests := context.WithCancel(context.Background())
	defer endRequests()
	srv := &http.Server{
		Handler:           route(pages, endWith(streams, mcpapi.New(st, m, pages.Accepts, log))),
		BaseContext:       func(net.Listener) context.Context { return requests },
		ErrorLog:          stdlog.New(httpErrors{log}, "", 0),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		// No ReadTimeout and WriteTimeout: they would end the MCP streams. The
		// handlers limit how long a client may take to send its request.
	}

	var work sync.WaitGroup
	background, endBackground := context.WithCancel(ctx)
	defer endBackground()
	work.Go(func() { m.Run(background) })
	work.Go(func() {
		t := time.NewTicker(purgeEvery)
		defer t.Stop()
		purge(background, st, log, set.AuditDays, time.Now, t.C)
	})
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	log.Note(fmt.Sprintf("listening on %s for %s", ln.Addr(), set.PublicURL))

	select {
	case err = <-failed: // never http.ErrServerClosed: nobody has closed it yet
	case <-ctx.Done():
	}
	log.Note("stopping")
	limit, cancel := context.WithTimeout(context.Background(), stopLimit)
	defer cancel()
	stopHTTP(limit, srv, endStreams, endRequests)
	endBackground()
	if !finishes(limit, func() { m.Close(); work.Wait() }) {
		// The database is left as it is, which SQLite is made for: closing it
		// would wait for whoever still uses it.
		return errors.Join(err, errors.New("some projects did not stop in time"))
	}
	err = errors.Join(err, st.Close())
	log.Note("stopped")
	return err
}

// stopHTTP accepts nothing new and lets short requests finish.
func stopHTTP(limit context.Context, srv *http.Server, endStreams, endRequests func()) {
	defer time.AfterFunc(streamGrace, endStreams).Stop()
	ctx, cancel := context.WithTimeout(limit, requestGrace)
	defer cancel()
	if srv.Shutdown(ctx) != nil {
		endStreams()
		endRequests()
		srv.Close()
	}
}

// finishes runs f and reports whether it returned before ctx was done.
func finishes(ctx context.Context, f func()) bool {
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// route sends /p/ to the MCP endpoint and all else to the pages. It is no
// ServeMux because that would answer some paths itself, with a redirect.
func route(pages, mcp http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/p/") {
			mcp.ServeHTTP(w, r)
			return
		}
		pages.ServeHTTP(w, r)
	})
}

// endWith ends the requests to next when end is done, too.
func endWith(end context.Context, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(end, cancel)()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

type auditStore interface {
	PurgeAudit(olderThan time.Time) (int64, error)
}

// purge deletes the audit rows that are too old, now and at every tick.
func purge(ctx context.Context, st auditStore, log serverlog.Logger, days int, now func() time.Time, ticks <-chan time.Time) {
	for {
		if n, err := st.PurgeAudit(now().AddDate(0, 0, -days)); err != nil {
			log.Error("old audit rows could not be deleted", err)
		} else if n > 0 {
			log.Info(fmt.Sprintf("deleted %d audit rows older than %d days", n, days))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

// hubLog writes to hub.log. What an operator should see at once, errors,
// warnings and notes, also goes to the output of the process.
type hubLog struct {
	file    serverlog.Logger
	mu      sync.Mutex
	console io.Writer
}

func (l *hubLog) Info(msg string) {
	msg = lang.Pick(lang.English, msg)
	l.file.Info(msg)
	if strings.HasPrefix(msg, "WARNING") {
		l.print(msg)
	}
}

func (l *hubLog) Error(msg string, err error) {
	msg = lang.Pick(lang.English, msg)
	if err != nil {
		err = errors.New(lang.Pick(lang.English, err.Error()))
	}
	l.file.Error(msg, err)
	if err != nil {
		msg += " | " + err.Error()
	}
	l.print("ERROR " + msg)
}

// Note is an Info for both.
func (l *hubLog) Note(msg string) {
	msg = lang.Pick(lang.English, msg)
	l.file.Info(msg)
	l.print(msg)
}

func (l *hubLog) Close() {}

func (l *hubLog) print(msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintln(l.console, "mcplogview-hub:", strings.TrimRight(msg, "\n"))
}

// httpErrors passes the messages of net/http on. After a panic they have its
// value, which may quote anything, so only the place is kept.
type httpErrors struct{ log serverlog.Logger }

// The value may have several lines, too, so only what is surely a place counts.
var stackLine = regexp.MustCompile(`^\t\S+\.(go|s):\d+( \+0x[0-9a-f]+)?\n?$`)

func (e httpErrors) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if strings.Contains(msg, "panic serving") {
		_, stack, _ := strings.Cut(msg, "\n")
		var keep []string
		for l := range strings.Lines(stack) {
			if stackLine.MatchString(l) {
				keep = append(keep, l)
			}
		}
		e.log.Error("panic while serving a request", errors.New(strings.Join(keep, "")))
		return len(p), nil
	}
	e.log.Info("http: " + msg)
	return len(p), nil
}
