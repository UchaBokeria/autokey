# automation — stealth Chrome UI driver that mints API keys

`cmd/apikey` walks the local Meta mock in a real Chrome window and prints
a fresh API key to stdout:

```fish
go run ./cmd/apikey -email you@example.com
# mmeta-mock-key-23-a1b2c3d4
```

Logs go to stderr (`[apikey] ...` per step); **stdout carries only the key**.
Requires Chrome installed (`CHROME_PATH` overrides discovery) and the mock
router running (`localplatform/router/run.fish`).

## Spike result: CDP-direct won

Path 1 — **playwright-go + system Chrome channel — BLOCKED, not on merit.**
The library resolves fine, but its Node driver is gone from every CDN host
(`playwright-{azureedge,akamai,verizon}` all 404 for 1.49–1.55;
`prss.microsoft.com` 400s). No driver, no playwright-go, in this
environment. If the CDN recovers, path 1 is one `go get` away and the
flow code (`internal/ui`) is driver-agnostic by design.

Path 2 — **CDP-direct in Go — WORKS.** `internal/cdp` is ~300 lines over
stdlib + `nhooyr.io/websocket` (the module's only dependency): target
management over HTTP, one websocket with flattened sessions, evaluate /
navigate / screenshot / trusted input. Zero downloads, single binary,
full fingerprint control. Verified end to end: fresh profile,
`headless=new`, real channel → auth → OTP → onboarding → dashboard →
created key printed.

Path 3 — extension bridge — rejected per decision (sole-debugger
conflicts, profile coupling).

## Stealth posture

- Real Chrome channel (`/opt/google/chrome/chrome`), `headless=new` —
  no `navigator.webdriver`, no headless tells, no `--enable-automation`.
- Fresh temp profile per run, 1366×768, `en-US` + `America/New_York`.
- Human timing: 80–250ms keystroke jitter, 300–900ms inter-step pauses,
  scroll-into-view before every click.
- Input exclusively via trusted CDP keyboard/mouse (`dispatchKeyEvent`
  with correct Windows VK codes — `ord()` is wrong for punctuation:
  `.` needs 190, not 46/Delete — plus `dispatchMouseEvent`
  press/release). Never programmatic value sets.
- CAPTCHA policy: `CaptchaCheck` after auth steps — detect → screenshot →
  abort with `blocked-captcha`, never solve.

## Text-first element strategy

Nothing depends on tags, ids, or classes (all Comet-hashed and fluid):

- Buttons/links by normalized visible text (`ClickText`, exact or
  contains), coordinates from `getBoundingClientRect` after
  `scrollIntoView`.
- Inputs by geometry: `inputCenters` (name screens), email-excluding
  filter for onboarding (the prefilled account-email field must NOT be
  overwritten — clearing it disables Get started).
- Dialogs scoped to native `dialog[open]` — the app pre-renders hidden
  dialogs whose copy pollutes `body.innerText` ("New API key created"
  matches before anything is created). All dialog waits/reads use the
  open dialog's text; page-wide text is never trusted inside a dialog.
- Every navigation click verifies its effect (`ClickAdvance`: re-query
  fresh coords, retry ×3) because Comet re-renders shift elements
  mid-click. Name fills read back values and retype on mismatch.
- Known app constraints encoded: names reject digits (`sprkoct2`
  fails validation — defaults are `Test User`), OTP is `123456`, key
  names need ≥3 chars, the created dialog shows the value exactly once
  (`mmeta-mock-*`).

## Layout

```
automation/
  cmd/apikey/main.go      CLI: flags, launch, run flow, print key
  internal/cdp/client.go  DevTools client (raise SetReadLimit: screenshots
                          and flight data dwarf nhooyr's 32KB default —
                          that exact hang cost a debugging cycle)
  internal/stealth/launch.go  real-channel launcher, fresh profile
  internal/ui/ui.go       text finders, human timing, captcha gate
  internal/ui/flow.go     auth -> OTP -> onboarding -> dashboard -> key
```
