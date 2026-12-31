package web

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// hooked runs hook when the body is read for the first time.
type hooked struct {
	io.Reader
	hook func()
	once sync.Once
}

func (h *hooked) Read(p []byte) (int, error) {
	h.once.Do(h.hook)
	return h.Reader.Read(p)
}

// postDuring sends a form; during runs while it is on its way.
func (p *person) postDuring(target string, form url.Values, header bool, during func()) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", target, nil)
	if header {
		r.Header.Set("X-CSRF-Token", p.csrf)
	} else {
		form.Set("csrf", p.csrf)
	}
	r.Body = io.NopCloser(&hooked{Reader: strings.NewReader(form.Encode()), hook: during})
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: "hub_session", Value: p.session()})
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, r)
	return w
}

// What a user lost while the form was on its way does not count any more.
func TestRightsAreReadAfterTheForm(t *testing.T) {
	for _, loss := range []string{"demoted", "disabled", "signed out"} {
		for _, header := range []bool{false, true} {
			for _, c := range []struct {
				target  string
				form    url.Values
				demoted int
			}{
				{"/users/SELF/sysadmin", url.Values{"value": {"1"}}, 403},
				{"/users/SELF/disabled", url.Values{"value": {"0"}}, 403},
				{"/projects/shop/rename", url.Values{"name": {"Taken"}}, 404},
				{"/admin/projects/shop/move", url.Values{"group": {"ops"}}, 404},
				{"/tokens/TOKEN/revoke", url.Values{}, 404},
			} {
				t.Run(fmt.Sprint(loss, header, c.target), func(t *testing.T) {
					s := newOffice(t)
					fill := s.prepare(t)
					s.sysadmin(t, "sue") // so that sam is not the last one
					p := s.sysadmin(t, "sam")
					before := ""
					w := p.postDuring(strings.ReplaceAll(fill.Replace(c.target), "SELF", p.user.ID), c.form, header, func() {
						switch loss {
						case "demoted":
							must(t, s.st.SetSysAdmin(p.user.ID, false))
						case "disabled":
							must(t, s.st.SetDisabled(p.user.ID, true))
						default:
							must(t, s.st.DeleteSession(p.session()))
						}
						before = s.dump(t)
					})
					want := 401
					if loss == "demoted" {
						want = c.demoted
					}
					if before == "" || w.Code != want {
						t.Errorf("status %d, want %d", w.Code, want)
					}
					if s.dump(t) != before {
						t.Error("the request changed something")
					}
				})
			}
		}
	}
}

// Two administrators who act on each other at the same moment both passed the
// check of the route; the second one must notice what the first one did.
func TestAdministratorsDemotingEachOther(t *testing.T) {
	for _, what := range []string{"sysadmin", "disabled"} {
		s := newOffice(t)
		a, b := s.sysadmin(t, "ann"), s.sysadmin(t, "bob")
		s.sysadmin(t, "third")
		value := map[string]string{"sysadmin": "0", "disabled": "1"}[what]
		// b's request is past the route's check when a's is carried out.
		stale := func(p *person, target string) *http.Request {
			u, err := s.st.User(p.user.ID)
			must(t, err)
			r := httptest.NewRequest("POST", "/users/"+target+"/"+what, nil)
			r.PostForm = url.Values{"value": {value}}
			r.SetPathValue("id", target)
			return r.WithContext(withLogin(r.Context(), login{user: u, csrf: p.csrf}))
		}
		handle := map[string]http.HandlerFunc{"sysadmin": s.setSysAdmin, "disabled": s.setDisabled}[what]
		ra, rb := stale(a, b.user.ID), stale(b, a.user.ID)
		wa, wb := httptest.NewRecorder(), httptest.NewRecorder()
		handle(wa, ra)
		handle(wb, rb)
		if wa.Code != 303 || wb.Code != 403 {
			t.Errorf("%s: %d and %d", what, wa.Code, wb.Code)
		}
		if u, _ := s.st.User(a.user.ID); !u.SysAdmin || u.Disabled {
			t.Errorf("%s: %+v", what, u)
		}
	}
	for range 20 {
		s := newOffice(t)
		a, b := s.sysadmin(t, "ann"), s.sysadmin(t, "bob")
		s.sysadmin(t, "third")
		var wg sync.WaitGroup
		wg.Go(func() { a.post("/users/"+b.user.ID+"/sysadmin", "value", "0") })
		wg.Go(func() { b.post("/users/"+a.user.ID+"/sysadmin", "value", "0") })
		wg.Wait()
		ua, _ := s.st.User(a.user.ID)
		ub, _ := s.st.User(b.user.ID)
		if ua.SysAdmin == ub.SysAdmin {
			t.Fatalf("ann %t, bob %t", ua.SysAdmin, ub.SysAdmin)
		}
	}
}

// A client that does not finish its form is not waited for.
func TestSlowForm(t *testing.T) {
	s := newOffice(t)
	s.formWait = 50 * time.Millisecond
	p := s.sysadmin(t, "sam")
	srv := httptest.NewServer(s.Handler)
	defer srv.Close()
	for _, kind := range []string{"application/x-www-form-urlencoded", "multipart/form-data; boundary=x"} {
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		must(t, err)
		must(t, c.SetDeadline(time.Now().Add(20*time.Second)))
		fmt.Fprintf(c, "POST /tokens HTTP/1.1\r\nHost: x\r\nCookie: hub_session=%s; hub_lang=hu\r\nContent-Type: %s\r\nContent-Length: 1000\r\n\r\n--x\r\n", p.session(), kind)
		answer, err := io.ReadAll(c) // also shows that the connection ends
		c.Close()
		if err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 408 ") || !strings.Contains(string(answer), "túl sokáig") {
			t.Errorf("%s: %v %.200s", kind, err, answer)
		}
	}
	// The deadline is over once the form was read.
	req, err := http.NewRequest("POST", srv.URL+"/tokens", strings.NewReader(url.Values{"csrf": {p.csrf}, "name": {"x"}, "days": {"30"}}.Encode()))
	must(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: "hub_session", Value: p.session()})
	for range 2 {
		req.Body, _ = req.GetBody()
		res, err := srv.Client().Do(req)
		must(t, err)
		_, err = io.Copy(io.Discard, res.Body)
		must(t, err)
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Errorf("status %d", res.StatusCode)
		}
	}
}

func TestNavigationNamesThePage(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	for target, link := range map[string]string{"/": "/", "/projects/shop": "/", "/groups/web": "/", "/tokens": "/tokens", "/users": "/users", "/audit": "/audit", "/admin": "/admin"} {
		if w := p.get(target); !strings.Contains(w.Body.String(), `<a href="`+link+`" class="on" aria-current="page">`) {
			t.Errorf("%s: %s is not marked", target, link)
		}
	}
}
