# Feature backlog

What adbox-mcp does not cover yet, and roughly what each piece would cost.
Listed so the work does not have to be rediscovered.

## Status legend
- **HAVE** — implemented and verified
- **PART** — implemented, weaker than it should be
- **MISS** — not implemented
- **N/A** — deliberately excluded (group control, WebRTC)

---

## 1. MCP tools

| Capability | adbox tool | Status |
|---|---|---|
| Device list / info | `devices_list` / `device_info` | HAVE |
| Endpoint bookkeeping | `endpoints_add` / `endpoints_list` / `endpoints_remove` | HAVE |
| Shell | `device_shell` / `device_spawn` | HAVE |
| Display power | `device_screen_action power/sleep/wake` | HAVE |
| Screen audio | `device_screen_video` (audio auto-discovered) | PART — no explicit audio toggle |
| Tethering | `device_tether_start` / `device_tether_stop` | PART — no loss-rate control |
| UI automation | `device_ui_*` + `device_eval` | PART — narrower than raw u2 JSON-RPC |
| File transfer | `device_push` (base64 inline) | PART — no MD5 dedupe centre |
| App install | `device_push` | PART — no separate install step |
| Per-device proxy | **missing** | MISS |
| One-shot HTTP to device port | **missing** | MISS |
| WebView container | **missing** | MISS |
| WebView DevTools bridge | **missing** | MISS |
| Server settings | **missing** | MISS |

### Missing tools, in detail

**Per-device proxy** (`proxy_get`)
Returns a SOCKS5 URL that routes through a specific device, so the device's own
network becomes an egress. Two flavours: `direct` (local bridge port) and
`forward` (global gateway, username = UDID). This is what makes a phone usable
as a proxy node.

**One-shot HTTP to a device port** (`forward_http`)
Issues one HTTP request to a port on the device through the agent tunnel,
response capped at 1 MB. Useful for reaching a service the device runs (a local
dev server, a WebView DevTools endpoint) without a persistent forward.

**WebView container** (`webview`)
install / start(url) / stop. The APK is a WebView host that calls
`WebView.setWebContentsDebuggingEnabled(true)` so Chrome DevTools can attach.
Intent extras: `url`, `data_directory`, `js_bridge_name`. Small: one activity
holds the whole contract.

**WebView DevTools bridge** (`webview_devtools`)
Scans `/proc/net/unix` for `webview_devtools_remote_*`, forwards each abstract
socket to a host port, reports `cdp_endpoint` so a CDP client can attach, and
cleans up stale forwards. Without it, WebView automation on the device is not
reachable at all.

**Server settings** (`settings`)
get/set server settings. Only `auto_screen_off` today: turn the panel off
automatically when a device connects. Small, but it is the pattern for any
future knob.

---

## 2. Screen mirroring

| Capability | adbox | Status |
|---|---|---|
| H.264 video over WebSocket | hub.go | HAVE |
| Audio capture | `readAudioLoop` | PART — Opus parsed, playback unverified on API 30+ |
| Keyframe on demand | `device_screen_video keyframe` | HAVE |
| Video enable/disable | `device_screen_video enabled` | HAVE |
| Clipboard read | `readControlLoop` | HAVE |
| Clipboard write | `device_screen_clipboard` | HAVE |
| Rotation geometry | `readControlLoop` + info frame | PART — canvas resizes, no layout test |
| UHID keyboard/mouse | `device_screen_uhid` | PART — registers, input unverified |
| Multi-touch / pinch | `InjectTouchPointer` | HAVE |
| Touch / swipe / scroll | `device_screen_*` | HAVE |
| Two-finger back | `sendBack()` | HAVE |
| Right-click back | `sendBack()` | HAVE |
| `ControlOnly` mode | **missing** | MISS — control without video |
| Stream supervisor | **missing** | MISS — no auto-restart on encoder death |
| WebRTC / TURN | excluded | N/A — WebSocket chosen deliberately |
| Device pool | excluded | N/A — single control only |

### `control_only`
Runs scrcpy with `video=false` so only the control channel exists. Costs far
less CPU and battery than a full mirror when all you need is input injection.
Worth having: the encoder is the expensive part and this is the way to skip it.

### `stream_supervisor`
Watches a session and restarts it when the encoder dies (app rotation storms,
codec errors, the process being killed). Today a dead session stays dead until
`device_screen_start` is called again.

---

## 3. On-device agent

| Capability | adbox agent | Status |
|---|---|---|
| UIAutomator2 automation | `agent/app/src/main/java` | HAVE |
| Reflection evaluator | `Reflect.java` | HAVE |
| gnirehtet VpnService | `TetherController.java` | HAVE |
| WebView container | **missing** | MISS — see `webview` tool above |
| Socks5 server on device | `socks5/Socks5Main.java` | PART — see `proxy_get` |

---

## 4. HTTP API surface

adbox exposes MCP over stdio only. Everything it can do is an MCP tool; there is
no REST surface, by design. Any capability added here must therefore land as a
tool, which is what the table in section 1 tracks.

---

## 5. Priority

1. **`webview_devtools`** — the only way to reach a phone WebView from CDP.
   Without it, on-device browser automation does not exist.
2. **`proxy_get`** — turns a device into a network egress. Nothing else covers it.
3. **`forward_http`** — small, and the natural companion to `proxy_get`.
4. **`webview`** — install/start/stop; needs the APK built into `embedded/`.
5. **`control_only`** — cheap to add, large power win for input-only sessions.
6. **`stream_supervisor`** — resilience; matters once sessions run for hours.
7. **`settings` / `auto_screen_off`** — smallest, do last.
8. **tethering loss-rate** — weak-network simulation, niche.
