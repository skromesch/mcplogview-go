#!/usr/bin/env bash
# End-to-end smoke test of mcplogview-hub (compose.yaml in this folder).
#
# Builds the image, starts the stack with throw-away settings, a fake sign-in
# provider, an ssh server and a curl container on one network, and goes the way
# of a company: sign-in, group, project, member rule, ssh key, host key, source,
# token, reading a log as an MCP client, revoking the token. Then a Docker
# source, plugins from a zip file, from the server's folder and from a private git
# repository, one of them set up step by step, the import, the hardening, the secrets and the stop.
#
#   deploy/hub/smoke.sh
#
# Needs network access for the base images and `apk add`. It uses its own compose
# project, containers and images and removes them afterwards; it never touches
# your running containers or your .env.
set -euo pipefail
cd "$(dirname "$0")/../.."

for c in docker python3 ssh-keygen; do command -v "$c" >/dev/null || { echo "missing: $c" >&2; exit 2; }; done
for v in "${!HUB_@}"; do unset "$v"; done

tmp=$(mktemp -d)
proj="mlvhubsmoke$$"
image="$proj-hub:smoke"
tools="$proj-tools:smoke"
idp="$proj-idp"
sshd="$proj-logbox"
client="$proj-client"
gitbox="$proj-git"
gittoken="smoke-git-$(python3 -c "import secrets;print(secrets.token_hex(12))")"
demo="$proj-demo"
net="${proj}_default"
hub="$proj-hub-1"
port=$(python3 -c "import socket;s=socket.socket();s.bind(('127.0.0.1',0));print(s.getsockname()[1])")
password="smoke-$(python3 -c "import secrets;print(secrets.token_hex(12))")"

mkdir -p "$tmp/logs" "$tmp/plugins"
echo "local line one" > "$tmp/logs/app.log"
cat > "$tmp/env" <<EOF
HUB_PUBLIC_URL=http://hub:8080
HUB_ALLOW_HTTP=true
HUB_ADMIN_USER=root
HUB_ADMIN_PASSWORD='$password'
HUB_OIDC_CORP_LABEL=Acme
HUB_OIDC_CORP_ISSUER=http://$idp:9000
HUB_OIDC_CORP_CLIENT_ID=hub-client
HUB_OIDC_CORP_CLIENT_SECRET=oidctest-client-secret
HUB_PORT=$port
HUB_LOGS=$tmp/logs
HUB_PLUGINS=$tmp/plugins
HUB_UID=$(id -u)
HUB_IMAGE=$image
SSL_CERT_FILE=/etc/hub-ca.pem
EOF
# As in docs/hub.md, "A certificate authority of your own".
cat > "$tmp/ca.yaml" <<EOF
services:
  hub:
    volumes:
      - $tmp/ca.pem:/etc/hub-ca.pem:ro
EOF
export HUB_ENV_FILE="$tmp/env"
compose() { docker compose -p "$proj" -f deploy/hub/compose.yaml -f "$tmp/ca.yaml" --env-file "$tmp/env" --profile docker "$@"; }

cleanup() {
  status=$?
  if [ $status -ne 0 ]; then echo "--- container log:"; compose logs --no-color --tail 40 hub 2>&1 || true; fi
  docker rm -f -v "$idp" "$sshd" "$client" "$demo" "$gitbox" >/dev/null 2>&1 || true
  compose down -v >/dev/null 2>&1 || true
  docker image rm "$image" "$tools" >/dev/null 2>&1 || true
  rm -rf "$tmp"
  if [ $status -eq 0 ]; then echo "ALL OK"; else echo "FAILED" >&2; fi
  exit $status
}
trap cleanup EXIT

pass() { echo "  ok   $*"; }
fail() { echo "  FAIL $*" >&2; exit 1; }
expect_eq() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1 (got '$2', want '$3')"; fi; }
expect_has() { case "$2" in *"$3"*) pass "$1" ;; *) fail "$1 (no '$3' in: $(printf '%s' "$2" | tail -c 600))" ;; esac; }

# --- a browser: curl in a container, with one cookie jar per person ---------------

page=""     # the body of the last answer
answer=""   # its status and, for a redirect, the address

# visit PERSON PATH [curl options]
visit() {
  local who=$1 path=$2; shift 2
  local out
  out=$(docker exec "$client" curl -sS -b "/tmp/$who" -c "/tmp/$who" -H "Origin: http://hub:8080" \
        -w '\n%{http_code} %{redirect_url}' "$@" "http://hub:8080$path")
  answer=${out##*$'\n'}
  answer=${answer% }
  page=${out%$'\n'*}
}

# field NAME: the value of the first form field with this name on the last page.
field() {
  printf '%s' "$page" | python3 -c '
import html, re, sys
m = re.search(r"name=\"%s\" value=\"([^\"]*)\"" % sys.argv[1], sys.stdin.read())
print(html.unescape(m.group(1)) if m else "")' "$1"
}

# submit PERSON PAGE ACTION [name=value]...: sends a form of PAGE.
submit() {
  local who=$1 from=$2 action=$3 f; shift 3
  visit "$who" "$from"
  local args=(--data-urlencode "csrf=$(field csrf)" --data-urlencode "digest=$(field digest)")
  for f in "$@"; do args+=(--data-urlencode "$f"); done
  visit "$who" "$action" "${args[@]}"
}

# sign_in PERSON CLAIMS: through the provider, which signs in whom it is told to.
sign_in() {
  docker exec "$client" curl -sSf -X POST -d "$2" "http://$idp:9000/user"
  visit "$1" /auth/corp/start -L
  case "$answer" in 200*) visit "$1" / ;; *) fail "sign-in of $1: $answer" ;; esac
}

# --- MCP clients -------------------------------------------------------------------

# mcp TOKEN PROJECT VERSION BODY [curl options]: prints the body, then the status.
mcp() {
  local token=$1 project=$2 version=$3 body=$4; shift 4
  docker exec "$client" curl -sS -m 60 -w '\n%{http_code}' -H "Authorization: Bearer $token" \
    -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
    -H "Mcp-Protocol-Version: $version" "$@" -d "$body" "http://hub:8080/p/$project/mcp"
}
# A client of 2026-07-28 asks without a handshake.
call_new() {
  mcp "$1" "$2" 2026-07-28 '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"name":"'"$3"'","arguments":'"$4"'}}' \
    -H 'Mcp-Method: tools/call' -H "Mcp-Name: $3"
}
# An older one starts with it.
call_old() {
  local out
  out=$(mcp "$1" "$2" 2025-11-25 '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"smoke","version":"1"}}}')
  case "$out" in *'"protocolVersion":"2025-11-25"'*) ;; *) echo "handshake: $out"; return ;; esac
  mcp "$1" "$2" 2025-11-25 '{"jsonrpc":"2.0","method":"notifications/initialized"}' >/dev/null
  mcp "$1" "$2" 2025-11-25 '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"'"$3"'","arguments":'"$4"'}}'
}
status_of() { printf '%s' "${1##*$'\n'}"; }

# until_has SECONDS TEXT COMMAND...: repeats the command until its output has the text; prints it.
until_has() {
  local n=$1 text=$2 out=""; shift 2
  for _ in $(seq 1 "$n"); do
    out=$("$@" 2>&1) || true
    case "$out" in *"$text"*) break ;; esac
    sleep 1
  done
  printf '%s' "$out"
}

echo "== build ($proj)"
docker build -q -t "$tools" -f - . >/dev/null <<'EOF'
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal ./internal
RUN CGO_ENABLED=0 go build -o /idp ./internal/hub/oidctest/cmd && CGO_ENABLED=0 go build -o /gitbox ./internal/gittest/cmd
FROM alpine:3.22
RUN apk add --no-cache curl openssh-server git git-daemon && ssh-keygen -A \
 && adduser -D -s /bin/sh logreader && echo "logreader:$(head -c 24 /dev/urandom | base64)" | chpasswd \
 && mkdir -p /home/logreader/.ssh /var/log/remote && echo "remote line one" > /var/log/remote/app.log
COPY --from=build /idp /gitbox /usr/local/bin/
EOF
compose build >"$tmp/build" 2>&1 || { cat "$tmp/build"; fail "build"; }
echo "       image: $(docker image inspect -f '{{.Size}} bytes, user {{.Config.User}}' "$image")"

echo "== a missing setting stops the start with a message"
for v in HUB_PUBLIC_URL HUB_ADMIN_PASSWORD; do
  grep -v "^$v=" "$tmp/env" > "$tmp/env.missing"
  if out=$(HUB_ENV_FILE="$tmp/env.missing" docker compose -p "$proj" -f deploy/hub/compose.yaml --env-file "$tmp/env.missing" config 2>&1); then fail "starts without $v"; fi
  expect_has "without $v" "$out" "Set $v in .env"
done
if out=$(docker run --rm "$image" 2>&1); then fail "the image starts without settings"; fi
expect_has "the image without any setting" "$out" "HUB_PUBLIC_URL is required"

echo "== start"
# plugin_lua ID: a plugin with one source, whose only log has one line.
plugin_lua() {
  cat <<EOF
return { api_version = 1, setup = function()
  mcp.source.register{ id = "$1", label = "$1", children = function() return {} end,
    read = function() return { lines = { "plugin line of $1" } } end }
end }
EOF
}
# The git host comes first, as the hub is to trust its certificate.
plugin_lua plug-git > "$tmp/git.lua"
docker create --name "$gitbox" "$tools" gitbox :443 "$gitbox" oauth2 "$gittoken" /tmp/init.lua >/dev/null
docker cp -q "$tmp/git.lua" "$gitbox:/tmp/init.lua"
docker start "$gitbox" >/dev/null
until_has 20 "commit" docker logs "$gitbox" > "$tmp/git.log"
commit=$(sed -n 's/^commit //p' "$tmp/git.log")
[ -n "$commit" ] || fail "the git host: $(cat "$tmp/git.log")"
docker exec "$gitbox" cat /tmp/ca.pem > "$tmp/ca.pem"
compose up -d >"$tmp/up" 2>&1 || { cat "$tmp/up"; fail "compose up"; }
docker network connect "$net" "$gitbox"
docker run -d --name "$idp" --network "$net" "$tools" idp :9000 "http://$idp:9000" >/dev/null
docker run -d --name "$sshd" --network "$net" "$tools" /usr/sbin/sshd -D -e >/dev/null
docker run -d --name "$client" --network "$net" "$tools" sleep 3600 >/dev/null
docker run -d --name "$demo" --network "$net" alpine:3.22 sh -c 'while true; do echo tick; sleep 0.3; done' >/dev/null
for _ in $(seq 1 60); do
  [ "$(docker inspect -f '{{.State.Health.Status}}' "$hub" 2>/dev/null)" = healthy ] && break
  sleep 1
done
expect_eq "container is healthy" "$(docker inspect -f '{{.State.Health.Status}}' "$hub")" healthy
visit nobody /healthz
expect_eq "/healthz without a sign-in" "$answer $page" "200 ok"
expect_eq "published on loopback only" "$(docker inspect -f '{{range .NetworkSettings.Ports}}{{range .}}{{.HostIp}} {{end}}{{end}}' "$hub")" "127.0.0.1 "

echo "== hardening"
uid=$(docker exec "$hub" id -u | tr -d '\r')
if [ "$uid" != 0 ]; then pass "runs as a non-root user (uid $uid)"; else fail "runs as root"; fi
if docker exec "$hub" sh -c 'touch /x' >/dev/null 2>&1; then fail "root filesystem is writable"; else pass "root filesystem is read-only"; fi
if docker exec "$hub" sh -c 'touch /logs/x' >/dev/null 2>&1; then fail "/logs is writable"; else pass "/logs is read-only"; fi
if docker exec "$hub" sh -c 'touch /plugins/x' >/dev/null 2>&1; then fail "/plugins is writable"; else pass "/plugins is read-only"; fi
expect_eq "data folder is closed to others" "$(docker exec "$hub" stat -c '%a %a' /data /data/hub.db | tr '\n' ' ')" "700 700 600 600 "
expect_eq "memory limit" "$(docker inspect -f '{{.HostConfig.Memory}}' "$hub")" 1073741824
docker exec "$hub" sh -c 'git --version && ssh -V && docker --version && test -s /etc/ssl/certs/ca-certificates.crt && test -f /usr/share/zoneinfo/Europe/Budapest' >/dev/null 2>&1 || fail "a tool, the CA certificates or the zone data are missing"
pass "git, ssh, docker, CA certificates and zone data are there"

echo "== the first system administrator"
sign_in anna '{"sub":"1","name":"Anna","email":"anna@acme.example","email_verified":true}'
visit anna /admin
case "$answer" in 403*|404*) pass "a new user is no administrator" ;; *) fail "a new user opens /admin: $answer" ;; esac
visit root /login
visit root /login --data-urlencode "csrf=$(field csrf)" --data-urlencode "next=/" --data-urlencode "user=root" --data-urlencode "password=$password"
case "$answer" in 303*) pass "the local admin signs in" ;; *) fail "local sign-in: $answer" ;; esac
visit root /users
anna=$(printf '%s' "$page" | python3 -c '
import html, re, sys
m = re.search(r"href=\"(/users\?[^\"]*)\"[^>]*>(?:(?!</a>).)*Anna", sys.stdin.read(), re.S)
print(html.unescape(m.group(1)) if m else "")')
[ -n "$anna" ] || fail "Anna is not in the list of users"
visit root "$anna"
promote=$(printf '%s' "$page" | grep -o '/users/[^"]*/sysadmin' | head -1)
submit root "$anna" "$promote" value=1
case "$answer" in 303*) pass "Anna is a system administrator" ;; *) fail "promote: $answer" ;; esac

echo "== group, project, member rule"
submit anna /admin /admin/groups id=acme "name=Acme"; case "$answer" in 303*) pass "group" ;; *) fail "group: $answer" ;; esac
for p in shop blog; do
  submit anna /groups/acme /groups/acme/projects id=$p "name=$p"; case "$answer" in 303*) pass "project $p" ;; *) fail "project: $answer" ;; esac
done
submit anna /projects/shop/members /projects/shop/members provider=corp kind=idpgroup value=developers role=reader
case "$answer" in 303*) pass "the company group developers reads shop" ;; *) fail "member rule: $answer" ;; esac

echo "== ssh key, source, host key"
submit anna /projects/shop/keys /projects/shop/keys/generate name=deploy
case "$answer" in 303*) pass "key pair" ;; *) fail "key pair: $answer" ;; esac
visit anna /projects/shop/keys
public=$(printf '%s' "$page" | python3 -c 'import html,re,sys; print(re.search(r"ssh-ed25519 [A-Za-z0-9+/=]+", html.unescape(sys.stdin.read())).group(0))')
printf '%s\n' "$public" | docker exec -i "$sshd" sh -c 'cat > /home/logreader/.ssh/authorized_keys && chown -R logreader /home/logreader/.ssh && chmod 700 /home/logreader/.ssh && chmod 600 /home/logreader/.ssh/authorized_keys'
submit anna /projects/shop/sources/new /projects/shop/sources type=ssh id=web label=Web "host=$sshd" port=22 user=logreader identityFile=ssh/keys/deploy path=/var/log/remote/app.log
case "$answer" in 303*) pass "source" ;; *) fail "source: $answer $(printf '%s' "$page" | tail -c 900)" ;; esac
submit anna /projects/shop/sources /projects/shop/sources/check id=web n=0
print=$(field fingerprint)
expect_eq "the page shows the host key of the server" "$print" "$(docker exec "$sshd" ssh-keygen -lf "/etc/ssh/ssh_host_$(field type | sed 's/^ssh-//;s/-.*//;s/^sha2$/ecdsa/')_key.pub" | cut -d' ' -f2)"
visit anna /projects/shop/sources/trust --data-urlencode "csrf=$(field csrf)" --data-urlencode "id=web" --data-urlencode "n=$(field n)" \
  --data-urlencode "host=$(field host)" --data-urlencode "port=$(field port)" --data-urlencode "type=$(field type)" --data-urlencode "fingerprint=$print"
expect_has "the source works once the key is trusted" "$page" 'class="status ok"'

echo "== a reader with a token"
sign_in rita '{"sub":"2","name":"Rita","email":"rita@acme.example","email_verified":true,"groups":["developers"]}'
visit rita /projects/shop; expect_eq "Rita sees shop" "$answer" 200
visit rita /projects/blog; expect_eq "but not blog" "$answer" 404
for path in /projects/shop/keys /projects/shop/members /projects/shop/audit /admin /audit /users; do
  visit rita "$path"; case "$answer" in 403*|404*) ;; *) fail "a reader opens $path: $answer" ;; esac
done
pass "and no page of the administrators"
submit rita /tokens /tokens name=laptop days=30
token=$(printf '%s' "$page" | grep -o 'mlv_[A-Za-z0-9_-]*' | head -1)
[ -n "$token" ] || fail "token: $answer"
pass "token"
chunk='{"sourceId":"web","maxLines":5}'
out=$(until_has 20 "remote line one" call_new "$token" shop read_log_chunk "$chunk"); expect_has "read_log_chunk, 2026-07-28 request" "$out" "remote line one"
out=$(call_old "$token" shop read_log_chunk "$chunk"); expect_has "read_log_chunk, 2025-11-25 handshake" "$out" "remote line one"
expect_eq "another project -> 404" "$(status_of "$(call_new "$token" blog read_log_chunk "$chunk")")" 404
expect_eq "wrong token -> 401" "$(status_of "$(call_new mlv_nope shop read_log_chunk "$chunk")")" 401
visit anna /projects/shop/audit
expect_has "audit row" "$page" read_log_chunk
expect_has "with the user" "$page" rita@acme.example

echo "== local and docker sources"
submit anna /admin/projects/shop/grants /admin/projects/shop/grants roots=/logs "containers=$demo"
case "$answer" in 303*) pass "allowed by a system administrator" ;; *) fail "grants: $answer" ;; esac
submit anna /projects/shop/sources/new /projects/shop/sources type=local id=file label=File path=/logs/app.log
submit anna /projects/shop/sources/new /projects/shop/sources type=docker id=ticker label=Ticker "container=$demo"
out=$(until_has 20 "local line one" call_new "$token" shop read_log_chunk '{"sourceId":"file"}'); expect_has "file of this server" "$out" "local line one"
out=$(until_has 20 tick call_new "$token" shop read_log_chunk '{"sourceId":"ticker","maxLines":2}'); expect_has "container of this server" "$out" tick
if docker exec "$hub" docker stop "$demo" >/dev/null 2>&1; then fail "the proxy allowed docker stop"; else pass "the proxy refuses to control containers"; fi

echo "== plugins"
# zipped ID FILE: that plugin in a zip file, inside one folder.
zipped() { plugin_lua "$1" | python3 -c 'import sys, zipfile; zipfile.ZipFile(sys.argv[1], "w", zipfile.ZIP_DEFLATED).writestr("demo/init.lua", sys.stdin.read())' "$2"; }
# upload NAME FILE
upload() {
  docker cp -q "$2" "$client:/tmp/upload.zip"
  visit anna "/projects/shop/plugins?name=$1"
  visit anna /projects/shop/plugins/upload --form-string "csrf=$(field csrf)" --form-string "digest=$(field digest)" --form-string "name=$1" -F "file=@/tmp/upload.zip"
}
for p in uploaded shelved; do
  submit anna /projects/shop/plugins/new /projects/shop/plugins "block={\"name\":\"$p\"}"
  case "$answer" in 303*) pass "block of $p" ;; *) fail "block of $p: $answer" ;; esac
done
# switch_on NAME
switch_on() {
  submit anna "/projects/shop/plugins?name=$1" /projects/shop/plugins/disabled "name=$1" value=0
  case "$answer" in 303*) pass "$1 is switched on" ;; *) fail "switching on $1: $answer $(printf '%s' "$page" | tail -c 900)" ;; esac
}
visit anna "/projects/shop/plugins?name=uploaded"
expect_has "the page tells what is missing" "$page" "has no files on the server yet"
expect_has "a new plugin is off" "$page" "Steps to switching it on"
zipped plug-one "$tmp/one.zip"
upload uploaded "$tmp/one.zip"
case "$answer" in 303*) pass "installed from an upload" ;; *) fail "upload: $answer $(printf '%s' "$page" | tail -c 900)" ;; esac
switch_on uploaded
out=$(until_has 20 "plug-one" call_new "$token" shop list_logs '{}'); expect_has "and running" "$out" "plug-one"
printf 'PK' > "$tmp/bad.zip"
upload uploaded "$tmp/bad.zip"
expect_eq "a broken zip file is refused" "$answer" 400
visit rita /projects/shop/plugins/upload --form-string "name=uploaded" -F "file=@/tmp/upload.zip"
case "$answer" in 403*|404*) pass "a reader cannot upload" ;; *) fail "a reader uploads: $answer" ;; esac

zipped plug-two "$tmp/plugins/shelved.zip"
visit anna "/projects/shop/plugins?name=shelved"
expect_has "the server's folder is offered" "$page" "/projects/shop/plugins/install"
submit anna "/projects/shop/plugins?name=shelved" /projects/shop/plugins/install name=shelved
case "$answer" in 303*) pass "installed from the server's folder" ;; *) fail "install: $answer $(printf '%s' "$page" | tail -c 900)" ;; esac
switch_on shelved
out=$(until_has 20 "plug-two" call_new "$token" shop list_logs '{}'); expect_has "and running" "$out" "plug-two"
expect_has "the first one still runs" "$out" "plug-one"
visit anna "/projects/shop/plugins?name=shelved"
expect_has "it is up to date" "$page" "up to date"
zipped plug-three "$tmp/plugins/.new"; mv "$tmp/plugins/.new" "$tmp/plugins/shelved.zip"
visit anna "/projects/shop/plugins?name=shelved"
expect_has "a new version shows as different" "$page" "differs"

echo "== a plugin that needs a setting: add, try, set up, switch on"
plugin_lua plug-four | sed 's/setup = function()/setup = function(o) mcp.log.info("smoke says hello") if not (o and o.host) then error("opts.host is missing") end/' > "$tmp/needy.lua"
python3 -c 'import sys, zipfile; zipfile.ZipFile(sys.argv[2], "w").write(sys.argv[1], "init.lua")' "$tmp/needy.lua" "$tmp/needy.zip"
docker cp -q "$tmp/needy.zip" "$client:/tmp/upload.zip"
visit anna /projects/shop/plugins/new
visit anna /projects/shop/plugins --form-string "csrf=$(field csrf)" --form-string "digest=$(field digest)" --form-string name=needy --form-string from=upload -F "file=@/tmp/upload.zip"
case "$answer" in 303*) pass "added with its files" ;; *) fail "add: $answer $(printf '%s' "$page" | tail -c 900)" ;; esac
submit anna "/projects/shop/plugins?name=needy" /projects/shop/plugins/try name=needy
visit anna "/projects/shop/plugins?name=needy"
expect_has "the trial tells the error" "$page" "opts.host is missing"
expect_has "and that it failed" "$page" "The trial failed"
expect_has "and what the plugin logged" "$page" "smoke says hello"
submit anna "/projects/shop/plugins?name=needy" /projects/shop/plugins/disabled name=needy value=0
expect_eq "it cannot be switched on yet" "$answer" 400
submit anna "/projects/shop/plugins/edit?name=needy" /projects/shop/plugins/edit name=needy 'block={"name":"needy","enabled":false,"opts":{"host":"10.0.0.5"}}'
submit anna "/projects/shop/plugins?name=needy" /projects/shop/plugins/try name=needy
visit anna "/projects/shop/plugins?name=needy"
expect_has "with the setting it loads" "$page" "The trial succeeded"
switch_on needy
out=$(until_has 20 "plug-four" call_new "$token" shop list_logs '{}'); expect_has "and running" "$out" "plug-four"
visit rita "/projects/shop/plugins?name=needy"
expect_eq "a reader does not see the log" "$answer" 403

echo "== a plugin that says in its plugin.json what it needs: fill in the form, switch on"
plugin_lua plug-asks | sed 's/setup = function()/setup = function(o) if o.release ~= "1.2.3" or o.mode ~= "fast" then error("wrong opts") end/' > "$tmp/asks.lua"
python3 -c '
import json, sys, zipfile
z = zipfile.ZipFile(sys.argv[2], "w")
z.write(sys.argv[1], "init.lua")
z.writestr("plugin.json", json.dumps({"description": "Smoke servers", "options": {
  "release": {"type": "string", "required": True, "title": "Release", "example": "1.2.3", "pattern": r"^\d+\.\d+\.\d+$"},
  "mode": {"type": "string", "enum": ["fast", "slow"], "required": True}}}))' "$tmp/asks.lua" "$tmp/asks.zip"
docker cp -q "$tmp/asks.zip" "$client:/tmp/upload.zip"
visit anna /projects/shop/plugins/new
visit anna /projects/shop/plugins --form-string "csrf=$(field csrf)" --form-string "digest=$(field digest)" --form-string name=asks --form-string from=upload -F "file=@/tmp/upload.zip"
visit anna "/projects/shop/plugins?name=asks"
expect_has "the page has its description" "$page" "Smoke servers"
expect_has "and names what is missing" "$page" "2 required settings are missing: Release (release), mode"
submit anna "/projects/shop/plugins?name=asks" /projects/shop/plugins/disabled name=asks value=0
expect_eq "it cannot be switched on yet" "$answer" 400
visit anna "/projects/shop/plugins?name=asks"
form=$(field form)
submit anna "/projects/shop/plugins?name=asks" /projects/shop/plugins/settings name=asks "form=$form" opt.release=1.2.3.4 opt.mode=fast
expect_eq "a value that does not fit is refused" "$answer" 400
submit anna "/projects/shop/plugins?name=asks" /projects/shop/plugins/settings name=asks "form=$form" opt.release=1.2.3 opt.mode=fast
case "$answer" in 303*) pass "the form is saved" ;; *) fail "settings: $answer" ;; esac
switch_on asks
out=$(until_has 20 "plug-asks" call_new "$token" shop list_logs '{}'); expect_has "and running" "$out" "plug-asks"

echo "== a plugin in a folder of a private git repository"
repo="https://$gitbox/acme/tools.git"
submit anna /projects/shop/plugins/new /projects/shop/plugins name=fromgit from=git "git=$repo" subdir=tools/logs git-token=wrong-token
expect_eq "a wrong access token is refused" "$answer" 400
expect_has "with the reason" "$page" "The sign-in was refused, or there is no such repository"
submit anna "/projects/shop/plugins?name=fromgit" /projects/shop/plugins/git-token name=fromgit "git-token=$gittoken"
case "$answer" in 303*) pass "the right one is saved" ;; *) fail "access token: $answer $(printf '%s' "$page" | tail -c 900)" ;; esac
submit anna "/projects/shop/plugins?name=fromgit" /projects/shop/plugins/sync name=fromgit
case "$answer" in 303*) pass "installed from git, with a certificate authority of its own" ;; *) fail "sync: $answer $(printf '%s' "$page" | tail -c 900)" ;; esac
expect_eq "only the folder is installed" "$(docker exec "$hub" ls -A /data/projects/shop/plugins/fromgit | tr '\n' ' ')" "init.lua "
switch_on fromgit
out=$(until_has 20 "plug-git" call_new "$token" shop list_logs '{}'); expect_has "and running" "$out" "plug-git"
visit anna "/projects/shop/plugins?name=fromgit"
expect_has "the page has the commit" "$page" "$commit"
case "$page" in *"$gittoken"*) fail "the page shows the access token" ;; *) pass "but not the access token" ;; esac
submit anna "/projects/shop/plugins?name=fromgit" /projects/shop/plugins/update-check name=fromgit
visit anna "/projects/shop/plugins?name=fromgit"
expect_has "it is up to date" "$page" "up to date"
docker exec "$gitbox" sh -c 'cd /tmp/repos*/acme/tools.git && git config user.name t && git config user.email t@example.com &&
  git update-ref refs/heads/main "$(git commit-tree -p main -m next "main^{tree}")"' || fail "a new commit"
submit anna "/projects/shop/plugins?name=fromgit" /projects/shop/plugins/update-check name=fromgit
visit anna "/projects/shop/plugins?name=fromgit"
expect_has "a new commit in the repository shows" "$page" "the repository has a newer commit"
expect_eq "the token is for the hub only" "$(docker exec "$hub" stat -c %a /data/projects/shop/secrets/.git-fromgit)" 600
expect_eq "and in no other file" "$(docker exec "$hub" sh -c 'grep -rlF "$1" /data /tmp 2>/dev/null' - "$gittoken" | tr '\n' ' ')" "/data/projects/shop/secrets/.git-fromgit "

echo "== import into the running hub, as in docs/hub.md"
mkdir -p "$tmp/old/log-skills"
ssh-keygen -q -t ed25519 -N "" -f "$tmp/old/id_web"
docker exec -i "$sshd" sh -c 'cat >> /home/logreader/.ssh/authorized_keys' < "$tmp/old/id_web.pub"
docker exec "$sshd" sh -c "sed 's/^/$sshd /' /etc/ssh/ssh_host_ed25519_key.pub" > "$tmp/old/known_hosts"
echo "# How to read web" > "$tmp/old/log-skills/web.md"
cat > "$tmp/old/mcplogview.json" <<EOF
{"sources": [{"type": "ssh", "id": "web", "label": "Web", "host": "$sshd", "user": "logreader", "identityFile": "~/.ssh/id_web", "path": "/var/log/remote/app.log"},
 {"type": "local", "id": "mine", "label": "Mine", "path": "/var/log/mine.log"}]}
EOF
tar -C "$tmp/old" -cf - . | compose exec -T hub sh -c 'mkdir -m 700 /tmp/import && tar -C /tmp/import -xf -'
imp() { compose exec -T hub mcplogview-hub import --group acme --id legacy --name Legacy --key /tmp/import/id_web --known-hosts /tmp/import/known_hosts "$@" /tmp/import 2>&1; }
if out=$(imp); then fail "a source that is not allowed was imported"; fi
expect_has "refused with the reason" "$out" "source mine: it reads a file of this server"
visit anna /projects/legacy; expect_eq "nothing is left of it" "$answer" 404
out=$(imp --skip-disallowed) || fail "import: $out"
expect_has "the allowed part is imported" "$out" "left out: source mine"
compose exec -T hub rm -rf /tmp/import
submit anna /projects/legacy/members /projects/legacy/members provider=corp kind=email value=rita@acme.example role=reader
out=$(until_has 20 "remote line one" call_new "$token" legacy read_log_chunk "$chunk"); expect_has "and served without a restart" "$out" "remote line one"

echo "== revoke"
visit rita /tokens
revoke=$(printf '%s' "$page" | grep -o '/tokens/[0-9]*/revoke' | head -1)
submit rita /tokens "$revoke"
expect_eq "a revoked token -> 401" "$(status_of "$(call_new "$token" shop read_log_chunk "$chunk")")" 401

echo "== stop"
submit rita /tokens /tokens name=second days=30
second=$(printf '%s' "$page" | grep -o 'mlv_[A-Za-z0-9_-]*' | head -1)
cursor=$(call_new "$second" shop read_log_chunk '{"sourceId":"file"}' | python3 -c 'import re,sys; print(re.search(r"cursor\\+\":\\+\"([^\"\\]+)", sys.stdin.read()).group(1))')
call_new "$second" shop follow_log '{"sourceId":"file","timeoutMs":30000,"cursor":"'"$cursor"'"}' >"$tmp/follow" 2>&1 &
follow=$!
docker exec "$hub" cat /data/projects/shop/ssh/keys/deploy /data/projects/legacy/ssh/keys/id_web > "$tmp/keys"
for _ in $(seq 1 20); do docker exec "$hub" grep -q tool=follow_log /data/hub.log && break; sleep 0.5; done
kill -0 "$follow" 2>/dev/null || fail "follow_log did not wait: $(cat "$tmp/follow")"
begin=$(python3 -c 'import time; print(time.time())')
compose stop hub >/dev/null 2>&1
took=$(python3 -c 'import sys,time; print(int(time.time()-float(sys.argv[1])))' "$begin")
wait "$follow" || true
expect_eq "exit code" "$(docker inspect -f '{{.State.ExitCode}}' "$hub")" 0
if [ "$took" -lt 10 ]; then pass "stopped in $took s with an open follow_log"; else fail "the stop took $took s"; fi

echo "== secrets"
compose logs --no-color hub > "$tmp/container.log" 2>&1
docker cp -q "$hub:/data/hub.log" "$tmp/hub.log"
expect_has "the container log is there" "$(cat "$tmp/container.log")" "listening on"
expect_has "hub.log is there" "$(cat "$tmp/hub.log")" "tool=read_log_chunk"
docker exec "$client" cat /tmp/anna /tmp/rita /tmp/root | awk 'NF >= 7 && length($7) > 20 {print $7}' > "$tmp/secrets"
grep -v -e '-----' "$tmp/keys" >> "$tmp/secrets"
printf '%s\n' "$token" "$second" "$password" "$gittoken" "$(printf 'oauth2:%s' "$gittoken" | base64 | tr -d '\n')" oidctest-client-secret 'PRIVATE KEY' >> "$tmp/secrets"
[ "$(wc -l < "$tmp/secrets")" -ge 15 ] || fail "too few secrets to look for"
expect_eq "no token, session, password or key in the container log" "$(grep -cFf "$tmp/secrets" "$tmp/container.log" || true)" 0
expect_eq "no token, session, password or key in hub.log" "$(grep -cFf "$tmp/secrets" "$tmp/hub.log" || true)" 0
