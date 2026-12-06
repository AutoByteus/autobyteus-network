# autobyteus-tailscale

The AutoByteus Tailscale program: the program behind the Tailscale extension (`private-network-tailscale`) of
[AutoByteus](https://github.com/AutoByteus). It keeps one AutoByteus node's membership of a private network
(Tailscale, through `tsnet`, in userspace), so nodes in different places reach each other without the person
setting up a VPN. The computer's own Tailscale app, if there is one, is never touched: this is a separate machine on
the network with its own state.

The program:

- **joins** the network by a sign-in link or an auth key, and keeps the membership in its state folder (a restart
  rejoins by itself);
- **hands over** every connection that arrives on this machine's private address, port 8000, to the AutoByteus node
  over the node's caller socket, first naming the caller the network proved;
- **relays** the node's and the desktop's connections to private addresses through a local HTTP proxy that takes
  only its own credential, new at every start;
- reports its state and the network's machines to its server part.

It is started and stopped by the Tailscale extension's server part. Nothing listens on the public internet.

Formerly `AutoByteus/autobyteus-network` (renamed in autobyteus-737, from version 0.2.0). GitHub redirects the old
repository's links, including the downloads of releases up to 0.1.0, so no new repository may ever take that name.

## Running

```text
autobyteus-tailscale --state-dir <dir> --hostname <name> --caller-socket <path>
                   [--listen-port 8000] [--control-url <url>] [--verbose] [--version]
```

| Flag | Meaning |
| --- | --- |
| `--state-dir` | the membership: Tailscale's state in `<dir>/tailscale`, and `<dir>/membership.json` |
| `--hostname` | this machine's name on the network |
| `--caller-socket` | the node's caller socket: a Unix socket, or on Windows a named pipe (`\\.\pipe\…`); the extension gets it as `ctx.privateNetwork.callerSocketPath` |
| `--listen-port` | the port on this machine's private address (8000: a node's private address is `http://<ip>:8000`) |
| `--control-url` | another coordination server (tests, self-hosted); Tailscale's by default |
| `--verbose` | the network library's verbose log on stderr |

Exit codes: 0 when stdin closed or the program was asked to stop (SIGTERM, SIGINT); 1 when it could not start; 2 for
missing flags. `TS_AUTHKEY` and `TS_AUTH_KEY` in the environment are ignored (cleared at start): an auth key is only
ever given through `useAuthKey`.

## The server part's channel: JSON lines on stdin and stdout

stdout carries only JSON lines; the log goes to stderr. Closing stdin stops the program.

```text
request (stdin)   {"id":"7","action":"status"}
                  {"id":"8","action":"useAuthKey","input":{"key":"tskey-auth-…"}}
reply   (stdout)  {"id":"7","ok":true,"result":{…}}
                  {"id":"8","ok":false,"error":{"code":"AUTH_KEY_REFUSED","message":"…"}}
event   (stdout)  {"event":"ready","result":{"version":"1.0.0"}}   once, first
                  {"event":"status"}                                 the state may have changed: ask `status`
                  {"event":"machines"}                               the machine list may have changed: ask `machines`
```

Requests are answered at the same time (a sign-in waiting for its link does not hold up a status).

| Action | Result |
| --- | --- |
| `status` | `{state, machine?: {name, ip, id, account}, message}`. `state` is one of `notJoined`, `waitingApproval`, `joined`, `expired`, `signedOut`, `unreachable`; `machine` only while joined |
| `machines` | `[{name, ip, id, account, sharedBy?, online}]`: every other machine of the network (empty unless joined). `id` is the network's stable machine ID, the same that the hand-over names; `account` is the account that added it (`null` for a tagged machine); `sharedBy` is set for a machine shared into this network from another one: its sharer, or else its owner's account (Tailscale flags no shared machine; one is known by its home tailnet's DNS name) |
| `relay` | `{port, credential}` of the relay |
| `signIn` | `{loginUrl}`: the network's sign-in link for this machine. `ALREADY_JOINED` while joined, also while it reconnects after a restart; `NO_SIGN_IN_LINK` when none came within 30 s. A link still open is given again; otherwise the login starts without any key an earlier `useAuthKey` gave |
| `useAuthKey` | `{key}` → the status after the network took the key (joined, or waiting for approval). `AUTH_KEY_INVALID`, `AUTH_KEY_REFUSED`, `ALREADY_JOINED` (while joined, also while it reconnects after a restart). The key is used for this join only, with the coordination server the program was started with (also after `leave`) |
| `leave` | signs this machine out of the network and forgets that it was joined → the status (`notJoined`) |
| `version` | `{version}` |

Other error codes: `BAD_REQUEST` (not a request), `UNKNOWN_ACTION`, `FAILED` (with the reason), `INTERNAL` (a fault in
one action; the program keeps running).

States: `waitingApproval` is a machine signed in that waits for the network administrator's approval. `expired`:
the machine's sign-in expired. `signedOut`: the machine was joined and is no longer (removed by an administrator, or
signed out elsewhere). `unreachable`: the program has not reached the network for 20 s; it keeps trying.

## The hand-over

For each connection on `<private ip>:8000` the program asks the network who it comes from, opens the caller socket,
writes one line, then passes the connection's bytes both ways:

```text
AUTOBYTEUS-CALLER {"machine":"<stable machine ID>","account":"<login>"|null,"ip":"<caller's private address: 100.x.y.z, or fd7a:… for an IPv6 caller>"}\n
```

A connection whose caller the network cannot name is closed and never reaches the node.

## The relay

An HTTP proxy on `127.0.0.1:<port>`, with `Proxy-Authorization: Basic base64("autobyteus:<credential>")`. A request
without that credential is answered `407` with `Proxy-Authenticate: Basic realm="AutoByteus Tailscale"`. It goes only
to private-network addresses (`100.64.0.0/10`, `fd7a:115c:a1e0::/48`; never a name, never another address: `403`):

- `CONNECT <ip>:<port>`: a raw tunnel (the node's peer connections; TLS and WebSocket from the desktop);
- an absolute-form request, `GET http://<ip>:8000/…`: forwarded, without the proxy credential (the desktop's
  windows on `http://` addresses).

## Privacy

The program is built with `ts_omit_logtail`: nothing is uploaded to Tailscale's log service (a decision for every
AutoByteus machine on the network; Tailscale's support has no logs from them). A build without the tag refuses to
start. Sign-in links and auth keys go only to the server part and never into a log.

It is also built with `ts_omit_peerapiserver`: the program opens no port on the computer's network interfaces. Its
only listener there is the relay on 127.0.0.1; the node's private address exists only inside the userspace network.
(Tailscale's peer API server would otherwise listen on every interface in userspace mode on macOS and Windows; nothing
here uses it: no Taildrop, no exit node.) A build with it refuses to start. WireGuard's UDP socket is the network's own
transport, as with any Tailscale client; it serves nothing of the node.

## Building and testing

```sh
go test ./...                    # unit tests, and the whole program against Tailscale's in-process test control
CGO_ENABLED=0 go build -trimpath -tags ts_omit_logtail,ts_omit_peerapiserver -o autobyteus-tailscale ./cmd/autobyteus-tailscale
go run ./tools/notices autobyteus-tailscale > THIRD_PARTY_NOTICES.txt
```

The tests never reach Tailscale's service: they run a coordination server, DERP and STUN in the test process.

Releases (`.github/workflows/release.yml`, run by hand) build `darwin-arm64`, `darwin-x64`, `linux-x64`, `linux-arm64`
and `win32-x64` from one commit, each archive with the program, `THIRD_PARTY_NOTICES.txt` (Tailscale's BSD notices
and every other module's) and this README, plus `SHA256SUMS`. Without `publish` the archives are only the run's
artifacts.

The Tailscale extension (`AutoByteus/autobyteus-extensions`, `private-network-tailscale/`) pins one release by each
archive's SHA-256. The release order, each step on the founder's word: this program's release (`v<version>`, published)
→ the extension's pinned `PROGRAM_SHA256` filled from this release's `SHA256SUMS` → the extension package → its
catalog entry and the catalog → the AutoByteus app that uses it.

## Third-party software

The program is built on [Tailscale](https://github.com/tailscale/tailscale)'s `tsnet` (BSD-3-Clause) and other open
source modules; their license texts are in `THIRD_PARTY_NOTICES.txt` in every release archive.
