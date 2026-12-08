#!/bin/sh
# Goes on where check-host.sh stops: on the den it left running, signs the
# agent in to a fake model provider, sends a message as the apps do and
# waits for the agent's reply, then runs a job and waits for its reply. The
# fake provider runs in den's container at https://model.test.
#
#   scripts/check-turn.sh docker ./den [container]
set -eu

runtime=$1
den=$2
name=${3:-den}
reply="Hello from the fake model."

step() { printf '\n== %s\n' "$*"; }
fail() {
	printf 'check-turn: %s\n' "$*" >&2
	"$runtime" logs "$name" 2>&1 | tail -30 >&2 || true
	exit 1
}
in_den() { "$runtime" exec -i "$name" "$@"; }
# waits up to two minutes for the command to print the fake model's reply.
await() {
	i=0
	until "$@" 2>/dev/null | grep -qF "$reply"; do
		i=$((i + 1))
		[ "$i" -lt 60 ] || return 1
		sleep 2
	done
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

step "a fake model provider in the container"
case $(in_den uname -m) in
aarch64 | arm64) arch=arm64 ;;
x86_64) arch=amd64 ;;
*) fail "no build for $(in_den uname -m)" ;;
esac
here=$(cd "$(dirname "$0")" && pwd)
(cd "$here/fakemodel" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$work/fakemodel" .)
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=model.test \
	-addext subjectAltName=DNS:model.test -keyout "$work/key.pem" -out "$work/cert.pem" 2>/dev/null
in_den mkdir -p /usr/local/lib/den-check
for f in fakemodel cert.pem key.pem; do
	in_den sh -c "cat > /usr/local/lib/den-check/$f" <"$work/$f"
done
in_den sh -c '
	cd /usr/local/lib/den-check && chmod 755 fakemodel &&
	cp cert.pem /usr/local/share/ca-certificates/model-test.crt && update-ca-certificates >/dev/null 2>&1 &&
	echo "127.0.0.1 model.test" >>/etc/hosts &&
	(nohup ./fakemodel :443 cert.pem key.pem >fakemodel.log 2>&1 &)'
sleep 1
in_den curl -sf https://model.test/v1/models | grep -q echo || fail "the fake provider does not answer"

step "den login"
printf 'fake-key\n' | "$den" login --base-url https://model.test/v1 --model echo fake

step "a message from the app"
token=$(in_den den app token | awk 'NF { print $1; exit }')
app() {
	method=$1 path=$2
	shift 2
	in_den curl -sk -X "$method" -H "Authorization: Bearer $token" "$@" "https://127.0.0.1:4400$path"
}
session=$(app POST /messages -d '{"text":"Hi","new":true}' | sed -n 's/.*"session":"\([^"]*\)".*/\1/p')
[ -n "$session" ] || fail "den took no message"
await app GET "/sessions/$session" || fail "no reply in session $session"
app GET "/sessions/$session"
echo

step "a job"
"$den" job add --schedule "in 1h" --name check-turn --title "Check turn" "Say hello."
"$den" job run check-turn
await "$den" job log check-turn || fail "the job run gave no reply"
"$den" job log check-turn
"$den" job rm check-turn

echo
echo "den answers in a chat and in a job"
