#!/usr/bin/env python3
"""Regenerate the pictures of the hub's web pages (docs/screenshots/hub/*.png).

Every picture is a page of the real `mcplogview-hub`, filled in and clicked in a
real browser without a window. The hub starts with an empty data folder in a
throw-away directory and gets made-up projects, people and servers. Beside it
run a sign-in provider that signs in whom it is told to, a git repository and an
ssh server. All of them listen on 127.0.0.1 only and are stopped at the end;
nothing else is contacted.

The local addresses, your user name and the token are rewritten in the page
before the picture is taken, and the run aborts if one of them is still in it.

Usage (from the repo root):
    CHROME=/path/to/chrome python3 docs/screenshots/hub.py [NAME...]

With names, e.g. `03-token`, only these pictures are written. Needs Go, git,
openssl, ssh-keygen, sshd and Chrome or Chromium (or its headless shell). With
ImageMagick (`magick`) the files get a third of the size.
"""
import base64
import getpass
import http.server
import json
import os
import select
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.path.join(HERE, "..", ".."))
OUT = os.path.join(HERE, "hub")
ROOT = os.path.realpath(tempfile.mkdtemp(prefix="mlv-hub-shots-"))
USER = getpass.getuser()
CHROMES = [os.environ.get("CHROME"), "chromium", "chromium-browser", "google-chrome", "chrome-headless-shell",
           "/Applications/Chromium.app/Contents/MacOS/Chromium",
           "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"]
PASSWORD = "only-for-the-pictures-" + os.urandom(8).hex()
TOKEN = "mlv_this-is-where-your-own-token-shows-once"
VERBOSE = os.environ.get("VERBOSE")
running = []


def path(*names):
    return os.path.join(ROOT, *names)


def write(name, text, mode=0o644):
    os.makedirs(os.path.dirname(path(name)), exist_ok=True)
    with open(path(name), "w") as f:
        f.write(text)
    os.chmod(path(name), mode)


def port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def env(**more):
    """The environment of all programs here: nothing of yours but PATH."""
    return {"PATH": os.environ["PATH"], "HOME": path("home"), "TMPDIR": path("tmp"), "TZ": "UTC", "LC_ALL": "C",
            "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1", **more}


def run(*argv, **kw):
    return subprocess.run(argv, check=True, env=env(), capture_output=True, text=True, **kw).stdout


def start(name, argv, **more):
    p = subprocess.Popen(argv, env=env(**more), stdin=subprocess.DEVNULL, stdout=open(path(name + ".log"), "w"),
                         stderr=subprocess.STDOUT, start_new_session=True)
    running.append(p)
    return p


# --- the servers --------------------------------------------------------------

PLUGIN = """return { api_version = 1, setup = function(opts)
  mcp.source.register{ id = "webservers", label = "Web servers", description = "Access and error logs of the web servers",
    children = function() return {} end, read = function() return { lines = {} } end }
  mcp.skill.register{ source = "webservers", text = "Each server has an access log and an error log. Start with the error log." }
  mcp.tool.register{ name = "server_errors", description = "The latest errors of one web server",
    schema = { type = "object", properties = { server = { type = "string", description = "Address of the server" } }, required = { "server" } },
    handler = function() return { lines = {} } end }
end }
"""
MANIFEST = {"description": "Logs of the web servers, read over ssh",
            "options": {"servers": {"type": "string", "required": True, "title": "Servers", "example": "10.0.0.5, 10.0.0.6",
                                    "description": "The addresses of the web servers, separated by commas"}},
            "needs": {"ssh": {"user": "logs"}}}


class Git(http.server.BaseHTTPRequestHandler):
    """git http-backend, for reading only."""

    def answer(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        where, _, query = self.path.partition("?")
        out = subprocess.run(["git", "http-backend"], input=body, capture_output=True, env=env(
            GIT_PROJECT_ROOT=path("git"), GIT_HTTP_EXPORT_ALL="1", PATH_INFO=where, QUERY_STRING=query,
            REQUEST_METHOD=self.command, CONTENT_TYPE=self.headers.get("Content-Type", ""),
            HTTP_CONTENT_ENCODING=self.headers.get("Content-Encoding", ""),
            GIT_PROTOCOL=self.headers.get("Git-Protocol", ""))).stdout
        head, _, data = out.partition(b"\r\n\r\n")
        fields = dict(l.split(": ", 1) for l in head.decode().split("\r\n") if l)
        self.send_response(int(fields.pop("Status", "200").split()[0]))
        for k, v in fields.items():
            self.send_header(k, v)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    do_GET = do_POST = answer

    def log_message(self, *_):
        pass


def commit(text, message):
    write("work/tools/webservers/init.lua", text)
    write("work/tools/webservers/plugin.json", json.dumps(MANIFEST, indent=2))
    git = ["git", "-C", path("work"), "-c", "user.name=dev", "-c", "user.email=dev@acme.example"]
    run(*git, "add", ".")
    run(*git, "commit", "-qm", message)
    run(*git, "push", "-q", path("git", "acme", "tools.git"), "HEAD:refs/heads/main")


def serve_git(at):
    run("git", "init", "-q", "--bare", "-b", "main", path("git", "acme", "tools.git"))
    run("git", "init", "-q", "-b", "main", path("work"))
    commit(PLUGIN, "webservers")
    run("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2", "-subj", "/CN=localhost",
        "-addext", "subjectAltName=DNS:localhost", "-keyout", path("git.key"), "-out", path("ca.pem"))
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(path("ca.pem"), path("git.key"))
    server = http.server.ThreadingHTTPServer(("127.0.0.1", at), Git)
    server.socket = ctx.wrap_socket(server.socket, server_side=True)
    threading.Thread(target=server.serve_forever, daemon=True).start()


def serve_ssh(at):
    write("remote/web.log", "2026-10-17T08:15:06Z ERROR payment gateway timeout after 5000ms order=10293\n")
    run("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", path("host_key"))
    write("authorized_keys", "", 0o600)
    # /var/log/shop is a folder of the throw-away directory for whoever logs in.
    write("command", f'#!/bin/sh\nexec sh -c "$(printf %s "$SSH_ORIGINAL_COMMAND" | sed "s#/var/log/shop#{path("remote")}#g")"\n', 0o755)
    write("sshd_config", f"""ListenAddress 127.0.0.1
Port {at}
HostKey {path("host_key")}
AuthorizedKeysFile {path("authorized_keys")}
ForceCommand {path("command")}
PasswordAuthentication no
KbdInteractiveAuthentication no
StrictModes no
UsePAM no
PidFile none
""")
    start("sshd", [shutil.which("sshd", path="/usr/sbin:/usr/local/sbin:" + os.environ["PATH"]), "-D", "-e", "-f", path("sshd_config")])


def wait(url):
    for _ in range(100):
        try:
            return urllib.request.urlopen(url, timeout=2).read()
        except OSError:
            time.sleep(0.1)
    raise SystemExit(f"{url} does not answer, see the logs:\n" + open(path("hub.log")).read())


# --- the browser ---------------------------------------------------------------

class Browser:
    """Chrome over its debugging pipe: JSON with a zero byte at the end."""

    def __init__(self):
        chrome = next((c for c in map(lambda c: c and shutil.which(c), CHROMES) if c), None)
        if not chrome:
            raise SystemExit("no Chrome found: set CHROME to its path")
        to_r, self.to = os.pipe()
        self.of, of_w = os.pipe()
        # The pipe is on the descriptors 3 and 4 of the browser.
        sh = f'exec "$0" "$@" 3<&{to_r} 4>&{of_w}'
        p = subprocess.Popen(["sh", "-c", sh, chrome, "--headless", "--remote-debugging-pipe", "--no-first-run",
                              "--disable-background-networking", "--disable-component-update", "--disable-sync",
                              "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE localhost", "--force-color-profile=srgb",
                              "--user-data-dir=" + path("chrome"), "about:blank"], env=env(), pass_fds=(to_r, of_w),
                             stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)
        running.append(p)
        os.close(to_r), os.close(of_w)
        self.buf, self.n, self.session, self.loads = b"", 0, None, 0
        target = self.call("Target.createTarget", url="about:blank")["targetId"]
        self.session = self.call("Target.attachToTarget", targetId=target, flatten=True)["sessionId"]
        self.call("Page.enable")
        self.call("Emulation.setEmulatedMedia", features=[{"name": "prefers-color-scheme", "value": "light"},
                                                          {"name": "prefers-reduced-motion", "value": "reduce"}])
        self.size(800)

    def read(self):
        while b"\0" not in self.buf:
            if not select.select([self.of], [], [], 30)[0]:
                raise SystemExit("the browser does not answer")
            more = os.read(self.of, 1 << 20)
            if not more:
                raise SystemExit("the browser has ended")
            self.buf += more
        one, _, self.buf = self.buf.partition(b"\0")
        msg = json.loads(one)
        self.loads += msg.get("method") == "Page.loadEventFired"
        return msg

    def call(self, method, **params):
        self.n += 1
        msg = {"id": self.n, "method": method, "params": params}
        if self.session:
            msg["sessionId"] = self.session
        os.write(self.to, json.dumps(msg).encode() + b"\0")
        while True:
            got = self.read()
            if got.get("id") == self.n:
                if "error" in got:
                    raise SystemExit(f"{method}: {got['error']}")
                return got["result"]

    def loading(self, do):
        before = self.loads
        do()
        while self.loads == before:
            self.read()

    def size(self, height, width=1280):
        self.call("Emulation.setDeviceMetricsOverride", width=width, height=height, deviceScaleFactor=1, mobile=False)

    def js(self, code):
        got = self.call("Runtime.evaluate", expression=code, returnByValue=True, awaitPromise=True)
        if "exceptionDetails" in got:
            raise SystemExit(f"{code[:200]}\n{got['exceptionDetails']}\n{self.js('document.body.innerText')}")
        return got["result"].get("value")

    def go(self, url):
        self.loading(lambda: self.call("Page.navigate", url=url))
        if VERBOSE:
            print("  at", self.js("location.href"))

    def fill(self, within="body", **fields):
        for name, value in fields.items():
            self.js("""(() => { const all = [...document.querySelectorAll(`%s [name="%s"]`)].filter((e) => e.type !== "hidden");
              const e = all.find((e) => e.type === "radio" && e.value === %s) ?? all[0];
              if (e.type === "radio") e.click(); else { e.value = %s; if (e.value !== %s) throw Error("no such choice"); }
              e.dispatchEvent(new Event("change", { bubbles: true })); })()"""
                    % (within, name, json.dumps(value), json.dumps(value), json.dumps(value)))

    def press(self, button, within="body"):
        """Presses the button or link with this text."""
        self.loading(lambda: self.js("""(() => { const e = [...document.querySelectorAll(%s + " :is(button, a)")]
            .find((e) => e.textContent.trim() === %s && !e.closest("details:not([open])")); if (!e) throw Error("no button " + %s); e.click(); })()"""
                                     % (json.dumps(within), json.dumps(button), json.dumps(button))))
        bad = self.js("""document.querySelector(".notice.bad")?.innerText""")
        if bad:
            raise SystemExit(f"{button}: {bad}")


# --- the pictures --------------------------------------------------------------

def main(only):
    os.makedirs(path("home")), os.makedirs(path("tmp")), os.makedirs(path("data"), 0o700), os.makedirs(OUT, exist_ok=True)
    for name, pkg in (("hub", "./cmd/mcplogview-hub"), ("idp", "./internal/hub/oidctest/cmd")):
        subprocess.run(["go", "build", "-ldflags", "-X github.com/skromesch/mcplogview-go/internal/buildinfo.Version=1.0.0",
                        "-o", path("bin", name), pkg], cwd=REPO, check=True)
    hub_port, idp_port, git_port, ssh_port = port(), port(), port(), port()
    hub, idp, repo = f"http://localhost:{hub_port}", f"http://localhost:{idp_port}", f"https://localhost:{git_port}"
    serve_git(git_port)
    serve_ssh(ssh_port)
    start("idp", [path("bin", "idp"), f"127.0.0.1:{idp_port}", idp])
    wait(idp + "/keys")
    start("hub", [path("bin", "hub"), "serve"], HUB_PUBLIC_URL=hub, HUB_LISTEN=f"127.0.0.1:{hub_port}", HUB_DATA=path("data"),
          HUB_ADMIN_USER="admin", HUB_ADMIN_PASSWORD=PASSWORD, HUB_ALLOW_HTTP="true", SSL_CERT_FILE=path("ca.pem"),
          HUB_OIDC_GITLAB_KIND="gitlab", HUB_OIDC_GITLAB_LABEL="GitLab", HUB_OIDC_GITLAB_ISSUER=idp,
          HUB_OIDC_GITLAB_CLIENT_ID="hub-client", HUB_OIDC_GITLAB_CLIENT_SECRET="oidctest-client-secret")
    wait(hub + "/healthz")

    b = Browser()
    subs = [(hub, "https://hub.example"), (repo, "https://gitlab.example"), (f"localhost:{git_port}", "gitlab.example"), (f"127.0.0.1:{ssh_port}", "10.0.0.5:22"),
            ("127.0.0.1", "10.0.0.5"), (str(ssh_port), "22"), (USER, "logs")]
    leaks = [USER, socket.gethostname(), socket.gethostname().split(".")[0], ROOT, "/Users/", "localhost:", "127.0.0.1",
             PASSWORD, *map(str, (hub_port, idp_port, git_port, ssh_port))]

    def shot(name, *parts, height=800, pad=24):
        """The window, or only what the parts (selectors) cover."""
        if only and name not in only:
            return
        b.size(height)
        b.js("""(() => { const subs = %s; const fix = (s) => { for (const [a, b] of subs) s = s.replaceAll(a, b);
              return s.replace(/mlv_[A-Za-z0-9_-]{20,}/g, %s); };
            const walk = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
            while (walk.nextNode()) walk.currentNode.data = fix(walk.currentNode.data);
            for (const e of document.querySelectorAll("input:not([type=file]), textarea")) { e.dataset.real = e.value; e.value = fix(e.value); }
            document.activeElement?.blur(); scrollTo(0, 0); return document.fonts.ready.then(() => 1); })()""" % (json.dumps(subs), json.dumps(TOKEN)))
        time.sleep(0.5)  # until the new size is drawn
        text = b.js("""document.body.innerText + [...document.querySelectorAll("input:not([type=hidden]), textarea")].map((e) => e.value).join("\\n")""")
        for leak in leaks:
            if len(leak) > 3 and leak in text:
                raise SystemExit(f"LEAK: {leak!r} is visible in {name}: " + next(l for l in text.split("\n") if leak in l)[:200])
        more = {}
        if parts:
            box = b.js("""(() => { const r = %s.map((s) => { const e = document.querySelector(s); if (!e) throw Error("no " + s); return e.getBoundingClientRect(); });
                const x = Math.min(...r.map((r) => r.left)), y = Math.min(...r.map((r) => r.top));
                return { x, y, width: Math.max(...r.map((r) => r.right)) - x, height: Math.max(...r.map((r) => r.bottom)) - y }; })()""" % json.dumps(parts))
            x, y = max(0, box["x"] - pad), max(0, box["y"] - pad)
            more = {"captureBeyondViewport": True, "clip": {"x": x, "y": y, "width": min(1280, box["x"] + box["width"] + pad) - x,
                                                             "height": box["y"] + box["height"] + 2 - y, "scale": 1}}
        file = os.path.join(OUT, name + ".png")
        with open(file, "wb") as f:
            f.write(base64.b64decode(b.call("Page.captureScreenshot", format="png", **more)["data"]))
        # The form may still be sent.
        b.js("""for (const e of document.querySelectorAll("[data-real]")) e.value = e.dataset.real""")
        if shutil.which("magick"):
            subprocess.run(["magick", file, "-strip", "-dither", "None", "-colors", "128", "-define", "png:compression-level=9", "PNG8:" + file], check=True)
        print(f"  wrote {name}.png, {os.path.getsize(file) // 1024} KB")

    def sign_in(**claims):
        b.call("Network.clearBrowserCookies")
        req = urllib.request.Request(idp + "/user", json.dumps(claims).encode(), method="POST")
        urllib.request.urlopen(req).read()
        b.go(hub + "/auth/gitlab/start")
        assert b.js("location.pathname") == "/", b.js("document.body.innerText")

    anna = dict(sub="1", name="Anna", email="anna@acme.example", email_verified=True)
    rita = dict(sub="2", name="Rita", email="rita@acme.example", email_verified=True)

    b.go(hub + "/login")
    shot("01-sign-in", height=560)

    # The local administrator makes Anna a system administrator.
    sign_in(**anna)
    b.call("Network.clearBrowserCookies")
    b.go(hub + "/login")
    b.fill(user="admin", password=PASSWORD)
    b.press("Sign in", "form")
    b.go(hub + "/users")
    b.loading(lambda: b.js("""[...document.querySelectorAll("a.item")].find((a) => a.textContent.includes("Anna")).click()"""))
    b.press("Grant rights")
    sign_in(**anna)

    # Groups and projects.
    b.go(hub + "/admin")
    b.fill("form.fields", id="globex", name="Globex")
    b.press("Create group")
    b.go(hub + "/admin")
    b.fill("form.fields", id="acme", name="Acme")
    b.press("Create group")
    for project in (("shop", "Web shop"), ("helpdesk", "Help desk")):
        b.go(hub + "/groups/acme")
        b.fill(id=project[0], name=project[1])
        b.press("Create project")
    b.go(hub + "/admin")
    shot("07-system", height=900)
    b.go(hub + "/")
    shot("08-projects", height=420)
    b.go(hub + "/groups/acme")
    b.fill(id="billing", name="Billing")
    shot("09-new-project", height=700)

    # A key, a source, the key of its server.
    keys = f"{hub}/projects/shop/keys"
    b.go(keys)
    b.fill(name="shop-logs")
    b.press("Generate key pair")
    write("authorized_keys", b.js("""document.querySelector("article.key pre").textContent"""), 0o600)
    b.go(f"{hub}/projects/shop/sources/new")
    b.fill(type="ssh", id="shop-web", label="Web server", host="127.0.0.1", port=str(ssh_port), user=USER, path="/var/log/shop/web.log",
           description="Requests and errors of the web shop", hint="Start with the lines that have ERROR.")
    b.js("""document.querySelector("#identityFile").value = "ssh/keys/shop-logs" """)
    shot("04-new-source", height=1120)
    b.press("Save")
    b.go(f"{hub}/projects/shop/sources")
    b.loading(lambda: b.js("""document.querySelector("a.item").click()"""))
    b.press("Check")
    shot("05-approve-server", height=780)
    b.press("I trust it")
    assert "The log can be read." in b.js("document.body.innerText"), b.js("document.body.innerText")

    # Members.
    b.go(f"{hub}/projects/shop/members")
    b.fill(kind="email", value="rita@acme.example", role="reader")
    b.press("Add member")
    b.go(f"{hub}/projects/shop/members")
    b.fill(kind="idpgroup", value="acme/backend", role="admin")
    b.press("Add member")
    b.go(f"{hub}/projects/shop/members")
    shot("06-members", height=800)

    # A plugin from git, from the start to the switch.
    b.go(f"{hub}/projects/helpdesk/keys")
    b.fill(name="webservers")
    b.press("Generate key pair")
    b.go(f"{hub}/projects/helpdesk/plugins/new")
    b.fill(**{"name": "webservers", "from": "git", "git": repo + "/acme/tools.git", "subdir": "tools/webservers"})
    shot("10-new-plugin", height=1180)
    b.press("Add plugin")
    page = f"{hub}/projects/helpdesk/plugins?name=webservers"
    b.go(page)
    shot("11-plugin-settings", "#steps-title", "#step-settings", height=1500)
    b.fill(**{"opt.servers": "10.0.1.5, 10.0.1.6", "need.ssh.networks": "10.0.1.0/24", "need.ssh.user": "logs", "need.ssh.key": "ssh/keys/webservers"})
    b.press("Save settings")
    b.go(page)
    b.press("Try")
    b.go(page)
    shot("12-plugin-tried", height=1000)
    b.press("Switch on", "#plugin-switch")
    commit(PLUGIN + "-- a newer version\n", "newer")
    b.go(page)
    b.press("Check now")
    b.go(page)
    shot("13-plugin-newer", height=760)

    # Somebody who only reads.
    sign_in(**rita)
    b.go(f"{hub}/projects/shop")
    shot("02-project", height=1090)
    b.go(hub + "/tokens")
    b.fill(name="laptop")
    b.press("Create token")
    shot("03-token", height=1040)


def stop():
    for p in running:
        if p.poll() is None:
            os.killpg(p.pid, signal.SIGTERM)
    for p in running:
        try:
            p.wait(10)
        except subprocess.TimeoutExpired:
            os.killpg(p.pid, signal.SIGKILL)
    shutil.rmtree(ROOT, ignore_errors=True)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))  # so that stop runs
    try:
        main(set(sys.argv[1:]))
    except BaseException:
        for log in ("hub.log", "sshd.log"):
            if VERBOSE and os.path.exists(path(log)):
                print(f"--- {log}\n" + open(path(log)).read()[-2000:])
        raise
    finally:
        stop()
