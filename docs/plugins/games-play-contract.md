# Games play contract v1

Target Ether 0.3.31. The plugin ID is `org.ether.games`. The library
has kind key `games`, experience `games` and levels `system → game`.
Detect the library by `experience: "games"` in Vela's library response.
Use normal library, item and children APIs for browsing. In search and direct
title opens, `media.role` is `system` for containers and `game` for leaves.
`canPlay` describes standard media playback; launchable leaves use the
launch endpoint. Play is a Vela
and browser action. Plex, Jellyfin and Emby receive browseable entries
with metadata and posters without playable media sources.

## Launch

`POST /vela/v0/titles/{id}/launch` performs the ordinary Vela title visibility
check and uses the same Authorization bearer and device headers as title
detail. Resolve the endpoint against the configured Ether base, preserving
its path prefix. The body is `{"parentOrigin":"https://vela.example"}`
for a web iframe and `{}` for native hosts. `parentOrigin` is an exact
HTTP(S) origin or the exact Vela Desktop origin `vela-app://app`. It must
match the request's Origin when supplied.
If the first runtime download is still running, return 503 with
`Retry-After` and problem code `preparing`. Retry only while the user is
waiting to play. Return 404 for an unavailable title, 409 with
`not_launchable`, `bios_missing` or `runtime_unavailable` for a visible
title that cannot launch. Errors use the Vela problem response.

A successful response (HTTP 200, `Cache-Control: no-store`) has this shape.
All fields are required. Empty arrays and objects indicate absence of
options or BIOS entries. A BIOS entry with no configured file has
`url: null`. Controller hints are advisory and button labels are in
the system's vocabulary. `coreOptions` contains EmulatorJS setting
keys and scalar values for the selected core.

```json
{
  "version": 1,
  "titleId": "00000000000000017a00000000000001",
  "system": "gb",
  "core": "gambatte",
  "romUrl": "https://ether.example/prefix/vela/v0/launch/TICKET/rom",
  "bios": [
    {"name":"gb_bios.bin","required":false,"url":null}
  ],
  "saves": {
    "sramUrl": "https://ether.example/prefix/vela/v0/launch/TICKET/sram",
    "statesUrl": "https://ether.example/prefix/vela/v0/launch/TICKET/states",
    "stateUrlTemplate": "https://ether.example/prefix/vela/v0/launch/TICKET/states/{slot}",
    "firstSlot": 1,
    "lastSlot": 10,
    "maxSramBytes": 2097152,
    "maxStateBytes": 33554432,
    "compatibilityKey": "4.2.3:gambatte:ROM-CONTENT-IDENTITY"
  },
  "controller": {
    "players": 1,
    "buttons": ["Up","Down","Left","Right","A","B","Start","Select"],
    "analog": false,
    "touchscreen": false
  },
  "coreOptions": {},
  "runtime": {
    "version": "4.2.3",
    "threads": false,
    "playerUrl": "https://ether.example/prefix/vela/v0/launch/TICKET/player/",
    "dataUrl": "https://ether.example/prefix/vela/v0/launch/TICKET/data/",
    "loaderUrl": "https://ether.example/prefix/vela/v0/launch/TICKET/data/loader.js"
  },
  "expiresAt": "2026-12-03T16:30:00Z"
}
```

The title launcher returns absolute URLs with Ether's externally visible
origin and forwarded path prefix, using Ether's trusted proxy policy.
Treat every URL as opaque except for appending a runtime relative path
to `dataUrl`, or replacing `{slot}` with a decimal integer. Navigate to
`playerUrl` without headers. Its HTML bootstraps the descriptor as `window.ETHER_LAUNCH`, sets
`window.ETHER_PARENT_ORIGIN` to the authorized parent or an empty string,
and loads the player module with `#game` as the mount point. Supply `core` as `EJS_core`,
`romUrl` as `EJS_gameUrl`, and `dataUrl` as `EJS_pathtodata`. The player
uses the supplied BIOS filename and URL (EmulatorJS uses a single BIOS URL
per launch, which may be a bundle when the core requires multiple files).
The selected core name is the concrete EmulatorJS core, never an alias
that allows the user to change cores within a launch.

Each path uses Ether's scoped bearer-in-URL approach, as in Vela's
`/read/{ticket}` and the plugin kind-media route. These launch tickets are
opaque, issued for one viewer, title, plugin and parent origin, and expire
30 minutes after issuance. The ticket authenticates the player, data,
ROM, BIOS and save operations. Send no browser credentials on these
requests and never pass the Vela bearer into the frame. Ether rechecks
library and viewer access on ticket use. Unknown, expired or inaccessible
tickets return 404. To renew, Vela repeats the authenticated launch before
expiry or after a ticket failure, then supplies the new descriptor to the
existing frame for subsequent saves. A reboot of an emulator that still
needs to load assets should use the new player URL. Tickets are secrets
and must stay out of analytics, logs, referrers and persistent client
storage.

## Player bridge and isolation

The Vela-owned runtime JS ships with the plugin's Ether-origin player
shell. Web embeds use an iframe sandbox with `allow-scripts` and opaque
origin. Pin messages to its WindowProxy, check `event.origin === "null"`
on web, and use a fresh random per-mount nonce of at least 128 bits. The
frame emits `hello` without a nonce when its listener is installed.
The parent responds with `init` carrying the nonce. The web parent must
use `targetOrigin: "*"` for the opaque frame. The frame checks the
parent's WindowProxy and the launch's `parentOrigin` and targets that
exact origin for replies. Native hosts expose the same message shapes
through their WebView bridge and restrict navigation to the player URL.

Every message is JSON text encoding
`{protocol:"ether.games",version:1,type,nonce?,id?,payload?}`. On web, send the
serialized string as the `postMessage` data.
After `hello`, the nonce is required. Parent commands carry a unique
string `id` and receive `ack` or `error` with the same `id`. Commands are
`init` (optional `{muted:true}`), `pause`, `resume`, `captureState` (`{slot}`),
`loadState` (`{slot}`), `renew` (the new descriptor) and `quit`.
A browser frame emits `startRequired` when its Start Game button is ready.
The host lets the viewer click inside the frame so the browser activates the
emulator's audio clock even when playing muted. Native hosts auto-start.
The player emits `ready` when it can play, `quit` after its final save
flush attempt, and `error` with `{code,message}` whenever an operation
fails. A capture acknowledgment means the state was committed to Ether.
The runtime loads SRAM before starting emulation and flushes dirty SRAM
periodically and on orderly quit.

Opaque web frames fetch scoped resources with `credentials: "omit"`.
Those endpoints allow `Access-Control-Allow-Origin: null` for opaque
requests and support OPTIONS preflight for the documented methods and
`Content-Type, Range, If-Match, If-None-Match`. Expose `ETag, Content-Range,
Accept-Ranges, Retry-After`. No credentialed CORS. Use `Vary: Origin`
and `Referrer-Policy: no-referrer`. The player's CSP permits its Ether
origin, blob workers as required, and WASM evaluation. It blocks external
network destinations and permits framing only by the authorized parent
origin (or none for a native top-level webview). The client sandbox must
remain in effect even when Vela and Ether share an origin.

## Bytes and runtime

ROM and configured BIOS URLs accept GET and HEAD, serve a known length
with byte ranges (206 with Content-Range, 416 for unsatisfiable ranges),
and serve opaque binaries as `application/octet-stream` or ZIP archives
as `application/zip`. Use `Cache-Control: private, no-store`,
`X-Content-Type-Options: nosniff` and CSP sandbox for the byte responses.
Use the system folder for ambiguous extensions such as `.bin` and
`.zip`. Titles that lack a required BIOS cannot launch. Optional BIOS
assets can be omitted, for example Game Boy boot ROMs. Firmware is
owner-supplied.

The plugin requests the upstream
[EmulatorJS 4.2.3 release asset](https://github.com/EmulatorJS/EmulatorJS/releases/download/v4.2.3/4.2.3.7z)
on first play, hashes the archive before use, and retains it separately
from the plugin. Its SHA-256 is
`07d451bc06fa3ad04ab30d9b94eb63ac34ad0babee52d60357b002bde8f3850b`.
Serve the release's `data/` via Ether, including compressed cores,
JavaScript, CSS, translations and `application/wasm` for WASM. Expose
upstream license and notices with the runtime. EmulatorJS stays a
separately fetched GPL-3.0 component. Browser CSP blocks EmulatorJS
upstream CDN fallbacks and version checks. V1 uses unthreaded cores so
opaque embeds need no cross-origin isolation. A future threaded player
would require an isolated context with COOP `same-origin` and COEP
`require-corp` and compatible embedding policy.

## Persistence

Blobs are stored by viewer, library game identity and slot. Devices
signed into the same viewer see the same blobs. The SRAM URL represents
one opaque save blob. The states URL represents a list of numbered slots
and each expanded state URL represents one opaque state blob.

| URL | Method | Result |
| --- | --- | --- |
| SRAM or slot | GET, HEAD | 200 with ETag and Content-Length, 404 if empty. GET sends application/octet-stream. |
| SRAM or slot | PUT | Raw application/octet-stream body. 204 with the new ETag. |
| SRAM or slot | DELETE | 204, including when already empty. |
| States | GET | 200 with `{"states":[{"slot":1,"byteLength":1024,"etag":"\"r1\"","updatedAt":"2026-12-03T16:00:00Z","compatibilityKey":"4.2.3:gambatte:ROM-CONTENT-IDENTITY"}]}`, sorted by slot. |

Send the descriptor's `compatibilityKey` in `X-Ether-State-Compatibility`
on state PUT. This header is allowed in CORS preflight. Ether rejects
mismatched state writes and reads with 409. States are tied to the runtime
release, core and ROM content. SRAM uses the stable game identity and is
not invalidated by a runtime upgrade. Out-of-range slots return 404.
Exceeded limits return 413, incorrect PUT media types return 415, and
unsupported methods return 405. All save responses use
`Cache-Control: private, no-store`.

Committed writes are atomic and last-write-wins by commit order. ETags
are opaque strong revisions. Clients can send `If-Match` with a previously
observed revision on PUT or DELETE, or `If-None-Match: *` on PUT for
create-only. A failed precondition returns 412 without changing the blob.

On 412 the client should keep its unsaved bytes, read the current ETag
and show that another device changed the save. An explicit overwrite
uses the newly observed ETag. An automatic retry must not overwrite the
other device's save. For a delete conflict, reread before confirming
the deletion again. A viewer-confirmed overwrite in the player sends
`overwrite: true` alongside the original command payload.

## Phone controllers

For games whose descriptor `controller.players` exceeds one, reserve
player 1 for the TV's controller and offer a join overlay with a QR code
for a free player slot. The overlay shows paired and free slots and lets
the TV user revoke a pairing or free and reassign a slot. The TV issues
one random token (at least 128 bits) per slot. It expires after two minutes
if unredeemed. The first accepted socket consumes the token. The assigned
slot lasts until disconnect, removal or game close. Joining again requires
a fresh QR code. Clear all pressed buttons and center all axes immediately
on disconnect, reassignment, or closing the game.

**LAN transport.** Vela's native TV host starts a LAN-only HTTP/WebSocket
listener while a game is open. The QR encodes
`http://<tv-lan-ip>:<port>/pad/<pairing-token>`. The TV serves the pad
document and its companion relative `pad.js` and `pad.css` assets. The
document opens the WebSocket at the same host's
`/pad/<pairing-token>/socket` and requires the WebSocket Origin to equal
the HTTP page's origin. Bind to the chosen LAN interface. Close the
listener, sockets and all tokens on game close. The shared bundle is
standalone under `assets/pad/` with entry `index.html`. It needs no
credentials and requests no external resources.

**Ether relay.** For a browser or a TV without a LAN listener, the player
frame opens `{launch}/controllers/socket` using the ticket in the URL
and the usual ws/wss equivalent. The host accepts an opaque Origin
(`null`) or the launch's origin. The host channel sends
`{"type":"reserve","slot":2}` and receives
`{"type":"reserved","slot":2,"url":"https://ether.example/prefix/vela/v0/pad/PAIRING_TOKEN"}`.
It can send `{"type":"revoke","slot":2}` to release the slot. The player
frame forwards the reserved URL to Vela's QR overlay over the existing
bridge. The pair-token URL redirects to a trailing slash on both transports so
relative `pad.js`, `pad.css` and `socket` stay inside its scope. The Ether
relay serves the page in a CSP sandbox and accepts its opaque Origin
(`null`) at `/pad/PAIRING_TOKEN/socket` under the same API prefix. A phone socket
has access only to its own controller slot. Closing the host channel
releases every slot and invalidates all pairings. On launch renewal the
frame uses a new host socket before showing new pairing URLs. Clients
must treat pairing and host URLs as credentials.

**Controller wire v1.** JSON text frames, maximum 1 KiB per frame. The
phone receives `{"type":"joined","slot":2,"controller":{"players":4,"buttons":["Up","Down","Left","Right","A","B","Start"],"analog":true,"touchscreen":false}}`.
Its first input has sequence 1. Sequences are integers that strictly
increase per socket. The host discards stale sequences, unknown buttons,
unknown axes and out-of-range values. The host enforces the slot from
the token. The phone sends only input as shown below. The relay forwards
the same event with a server-assigned `slot` field. The host emits
`{"type":"joined","slot":2}` and `{"type":"left","slot":2}` to the
frame as phones connect and disconnect. LAN hosts forward the same
assigned events using the `controllerInput` bridge command. For the relay, the parent uses
`reserveController` and `revokeController` with `{slot}`. The frame emits
`controllerReserved` with `{slot,url}` and `controllerJoined` or
`controllerLeft` with `{slot}`. Optional
`{"type":"haptic","durationMs":30}` messages from the host request a
short vibration on supporting phones. The pad uses pointer IDs for
multitouch, releases on cancellation, and presents a landscape layout
with scrolling and zoom gestures suppressed over the controls.

```json
{"type":"button","seq":1,"button":"A","down":true}
{"type":"button","seq":2,"button":"A","down":false}
{"type":"axis","seq":3,"axis":"lx","value":-0.65}
```

Axes are `lx`, `ly`, `rx` and `ry` in [-1, 1]. Button names match
the exact case of the controller hints. Map names via the runtime's
per-system RetroPad mapping, then use the pinned EmulatorJS
`gameManager.simulateInput(slot - 1, index, value)`. Digital values
are 0 or 1. Analog axes map to the positive and negative direction
indices and the inactive direction is explicitly cleared. Analog
magnitudes are scaled to 0x7fff. Slots 2–4 therefore address ports 1–3.
Only game inputs are mapped. EmulatorJS menu and save shortcuts are
outside the phone protocol. Core and title support determine whether
the game responds to those ports. This is same-screen play. Controllers
never receive game, viewer, media or save credentials or data.

### Core manifests and compressed input

For each unthreaded variant (`<core>` and `<core>-legacy`), the
`data/cores/<variant>-wasm.data` route returns application/json with
`{"files":["fceumm_libretro.js","fceumm_libretro.wasm","build.json","core.json","license.txt"]}`
for FCEUmm. Fetch the named bytes under
`cores/extracted/<variant>/<filename>` relative to `runtime.dataUrl`. The
manifest is at `cores/<variant>-wasm.data` relative to the same base.
Use the actual filename list for the selected variant. Ether extracts these files
from the SHA-256-verified upstream 4.2.3 asset and serves the original file bytes.
Browser compression workers are not used. ROM and BIOS URLs can end in the
actual escaped filename so the player can preserve its extension locally.
Single-ROM ZIPs use an unpacked ROM URL. Arcade ZIP sets remain whole because
the arcade core reads the set itself. V1 takes individual BIOS files and
does not import arbitrary BIOS archives.
