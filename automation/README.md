# automation — stealth Chrome UI driver that mints API keys

`cmd/apikey` walks the local Meta mock in a real Chrome window and prints
a fresh API key to stdout:

```fish
go run ./cmd/apikey -email you@example.com
# mmeta-mock-key-23-a1b2c3d4
# with pool card: -card-number 5167460676832706 -card-exp 09/30 -card-cvv 311 -card-name "Test User"
# (defaults are the empty test card above; override per run or wire pool values)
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
billing → API keys → created key printed (4/4 consecutive green runs).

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

## Billing step (`internal/ui/billing.go`)

Dashboard → billing → add card → API keys, same text-first rules:

- **Param-preserving nav, never sidebar clicks or bare routes.**
  Bare `/billing` renders shell-only (no params, no content); sidebar
  `Billing` clicks mis-land under Comet re-renders (observed → `/status`).
  The router treats a param'd direct load identically to a sidebar click
  (fresh document request either way), so routes are rebuilt from the live
  location: `origin + /billing + ?team_id=…&project_id=…`.
- **Iframe-piercing finders.** Billing content lives in the same-origin
  `/api/billing/embed` iframe; top `body.innerText` never includes it.
  All billing waits/coords scan top + `iframe.contentDocument` and resolve
  absolute viewport coords (iframe offset + inner rect).
- **Placeholder-anchored inputs.** The add-card modal (`div.ov.on`, not a
  native `<dialog>`) uses placeholders: `Name on card / Card number /
  MM/YY / CVV` + full-width `Save`. No country step exists in this mock
  (belongs to other billing tasks) — country selection is skipped, never
  fatal.
- **In-memory card state.** The mock never persists cards: save → verify
  `How you'll pay / Default` in the same iframe, then nav to API keys
  with no refresh in between. PAN never logged (last4 only).
- **Slow account list.** The auth chooser renders many `Continue as` rows;
  the flow waits up to 30s for either landing state before branching
  (exact `Log into another account`, fallback contains `another account`),
  instead of a single immediate check.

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
  internal/ui/billing.go  billing iframe flow + placeholder inputs
```
