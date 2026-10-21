# Spec: browserFlow + omegameta (#1)

Parent: `grand-plan.md` (frozen core + Addenda A/B). This spec changes
nothing in the grand plan; it details implementation. Any conflict →
grand plan wins.

Status: planning/implementing. No live runs against omegameta until the
user approves the probe. Backend unfinished → OTP path is blind-built,
user tests manually.

## 1. Glossary (locked names)

- `browserFlow` — framework: per-request automated browser runs.
- `omegameta` — first service profile (internal employee platform).
- slug — local-part of the request email; unique link key for
  OTP/cards/keys per request.
- No other service names exist yet. Do not invent any.

## 2. Service registry (dynamic domain, B2)

- Config: `services.<name>.base_url` (http/https, validated at set time).
- CLI: `autokey services domain [name] [url]` (plural — `service`
  singular stays systemd). Show current when args omitted.
- Profile struct: `{Name, BaseURL, Steps, Selectors}` — domain never in code.
- Reminder: when devops publishes production, run
  `autokey services domain omegameta <prod-url>` then test manually.

## 3. Locator strategy (B3, hard requirement)

Order per element: accessible-label → visible text → role →
placeholder → css → xpath. First match wins. IDs/classes are last
resort. Scope covers top document **plus same-origin iframes**
(billing embeds render out-of-frame; top `innerText` never includes
them — verified on the mock 2026-10-05). Modal scope is structural:
native `dialog[open]` where present, overlay container (e.g.
`div.ov.on`) otherwise — never title/role guessing.
Profiles declare ordered fallback lists per element. A selector
health-check dry-run walks every step and fails fast before any
signup submit. UI change → update profile data, never framework code.

## 4. Driver (`internal/browser`)

- Interface `Driver`: Launch(ctx, opts) / NewContext(profileDir) /
  Goto / Fill / Click / WaitFor / Screenshot / Close.
- Backend 1: playwright-go, system Chrome channel
  (`Channel: "chrome"`, `ExecutablePath` fallback). Zero download when
  Chrome exists. Headless (`headless=new`).
- Backend 2 (shape only now): CDP-direct over localhost:9222 —
  no Node, no download. Activated only if spike says playwright fails.
- Stealth per request: fresh profile dir, real UA + Accept-Language,
  1366×768 viewport, en-US locale/timezone, languages/platform spoof,
  WebGL vendor/renderer spoof, chrome.runtime stub removal.
- Human timing: 80–250ms jittered keys, 300–900ms step pauses,
  mouse-move before click, scroll-into-view. Keyboard fill only,
  never evaluate-fill. No fixed sleeps for state (wait on DOM).
- Proxy (optional, browser egress only): `browser.proxy_url` config +
  `--proxy` per run + setup prompt. API/mail/direct stay direct.
  No credentials now — pluggable later.

## 5. Orchestrator (`internal/browserflow`)

- `Producer` implements `flow.KeyProducer` — zero changes to
  `details.go`, hook, or pool.
- Job model: `202 Accepted {request_id}` immediately; result via
  `GET /v1/requests/{id}`; live via `GET /v1/requests/{id}/stream`
  (chunked `data: {step,msg}`).
- Resume: steps idempotent-by-check (signed-in→skip, card-present→skip,
  keys-exist→return). Crash → re-POST resumes from persisted step state.
  Claim released on every exit path.
- Parallel: per-request browser contexts; pool Claim serializes cards;
  `browserflow.max_parallel` default 1, raise deliberately.
- Per-step structured log (`request_id, step, ms, ok, detail`) → hook
  JSONL + `request_steps` table (dashboard-visible).
- Screenshots on failure to `~/.autoApiKeys/runs/{req}/`; mask
  password/PAN inputs pre-capture; test asserts no 13–19-digit runs
  in log lines.

## 6. CAPTCHA/blocker recovery (configurable, default pause-manual)

- `browserflow.captcha_strategy`: `pause-manual` (default) |
  `abort-quarantine` | `backoff-retry` | `2captcha-solve` (opt-in, TWOCAPTCHA_KEY). Flag `--captcha-strategy`,
  setup prompt. No solvers, ever.
- pause-manual: hold job, dashboard/CLI resume.
- abort-quarantine: screenshot, mark `blocked-captcha`, release card,
  surface in dashboard.
- backoff-retry: fresh profile/IP, capped attempts.

## 7. Secrets (`request_accounts`, migration 004)

- Table: `request_id PK, slug, password_enc, dob, country, otp_used,
  created_at`. AES-256-GCM via existing `custom` envelope +
  `CUSTOM_CARD_KEY`. Decrypt command for debugging (mirror
  `cards show`). Never in hook JSONL (only last4/slug in logs).
- Password: `crypto/rand` 20 chars (upper/lower/digit/symbol), random
  per account. DOB: today − 20y via injectable clock.

## 8. omegameta profile (`internal/services/omegameta`)

- Prepare: slug = request email local-part (assert match at start);
  DOB today−20y; password random; country from card record
  (`--country` on `cards add`, default `US`; migration adds
  `custom_cards.country` + `cards.country` display column).
- Signup password-default: email → continue → password fields →
  remember-me tick if present → submit. Log each step.
- OTP fallback (blind-built, user tests): only if password path
  rejects; `WaitForOTP(email, hardened timeout)` concurrently with
  page load (buffer result); resend-once on timeout, then fail.
  Backend unfinished → expect this path broken until devops ships.
- Billing: billing page → add payment method → country (optional —
  skipped when absent; the mock has no country step) → PAN/expiry/
  CVV/name → save → wait confirmation token on DOM.
- Keys: API-keys page → create × qty → collect → return. Persistence
  via unchanged `tryCard` writes.
- DOB widget modes: profile declares `dob_mode`; try selects-first.

## 8a. Live-verified endgame (2026-10-06, user walkthrough, dev.meta.ai)

Manual pass with automation running alongside established the missing
ladder — every item implemented, text-anchored, optional where the mock
lacks it (mock stays green):

- Fresh email per run is REQUIRED twice over: recycled addresses also
  fail at send time (OTP never arrives). Failure shows no error — the
  code screen just never gets mail (distinguish from expired-code: no
  verdict vs inline `incorrect`).
- Entry CSRF flakiness (Meta bug): retry the `Start building` click up to
  3×; each attempt can land auth directly, so re-check between tries.
- Captcha (`Confirm you're human`, shield + Continue): gate detects
  (extended signatures), screenshots, aborts `blocked-captcha` per
  pause-manual — never solved. Rare in automation; operator solves
  externally and resumes.
- Photo upload (once per account, JPEG accepted): config
  `browserflow.profile_photo` + setup prompt + `services photo [path]`
  (validated: readable, image ext, ≤10MB) + dashboard Config presence +
  automation `uploadPhoto` via CDP `DOM.setFileInputFiles` (empty = skip).
- Blank white page between steps: patience, not failure — 60s onboarding
  boot wait; never treat early emptiness as an error.
- Billing extras ladder: `Add payment method` → `Select location and
  currency` (defaults USA/USD, immutable — `Next`) → card form
  (`Name on card` REQUIRED — validation error shows otherwise) →
  `Save` → optional `Business name` dialog — SKIP via X/Escape, never
  submit (legal/tax attestation stays human). Then API keys → obtain key.
- Your test card (`4413…9077`, live-confirmed Mastercard, "added to your
  account") stays the repo default for mock runs.

## 8b. Fresh email per run — hard rule (verified 2026-10-06, dev.meta.ai)

Meta throttles OTP per address: after ~10 code sends an address starts
getting `incorrect` verdicts on valid, freshly-delivered codes. Codes are
otherwise stable per address (same digits re-sent) — always use the latest
mail, feed within minutes. Consequences, all enforced:

- Every request mints a fresh unique address (`pool.CreateUniqueEmailUser`,
  uniqueness-checked against `requests`; 10-try loop). Never recycle.
- `keys generate --email` refuses addresses with done/pending requests;
  failed attempts may retry (same address, new run).
- Automation sends exactly one code request per run (no Resend clicks);
  live runs feed the code out-of-band (`-otp-file`).
- One login per browser profile per run (fresh temp default); `-profile`
  reuse is a debugging affordance only, never production.

## 8c. Billing recovery recipe (verified 2026-10-07, user walkthrough)

When billing sticks at "Loading billing...": LOG OUT + LOG BACK IN on the
same account (re-auth refreshes session/entitlement) → human check
("Confirm you're human" shield+Continue → Google reCAPTCHA Enterprise
"I'm not a robot" checkbox; operator solves, automation pauses via
`blocked-captcha`, never solves) → BLANK WHITE page ~10s (wait, never
verdict on emptiness) → payment section loads. Implemented:
`Flow.relogin` (account menu → Log out → full `auth()` → captcha gate →
60s settle), recovery round 2 in the surface loop (round 1 = patient wait,
round 2 = re-login, rounds 3-5 = reloads), reCAPTCHA signatures (text +
iframe marker) in `CaptchaCheck`, distinct re-login human-check errors
("solve in browser, then resume"). OTP-file feed must be re-armed by the
caller before the recovery round (delete consumed file).

## 8d. Mock verification notes (2026-10-05, localplatform router)

Verified live via `automation/cmd/apikey` (CDP-direct, 5/6 green across
two fix cycles; failures diagnosed from step logs, fixed, re-verified).
Applies to the mock; profile steps above stay authoritative for prod:

- Routes need params: bare `/billing` renders shell-only. Rebuild routes
  from the live location (`origin + route + ?team_id=…&project_id=…`);
  sidebar clicks mis-land under Comet re-renders (observed → `/status`).
- Billing is iframe-embedded (`/api/billing/embed`, same-origin):
  `Add payment method` / `Card details` / card state visible only via
  iframe-piercing finders; coords need iframe-offset correction.
- Card modal fields are placeholder-anchored (`Name on card`, `Card
  number`, `MM/YY`, `CVV`) + `Save`; no country step; card state is
  in-memory only (no refresh between save and keys; PAN never logged).
- Auth chooser renders slowly (many `Continue as` rows): wait up to 30s
  for either landing state before branching (exact `Log into another
  account`, fallback contains `another account`).

## 9. CLI + setup

- `cards add --country US` (optional, default USA); stored per card.
- `autokey services domain [name] [url]` (new plural group).
- Setup prompts: browser proxy URL (optional), captcha strategy
  (default pause-manual), max_parallel (default 1).
- Hook routes: `GET /v1/requests/{id}`, `GET /v1/requests/{id}/stream`
  (WriteTimeout 0 on stream route only).

## 10. Tests (no live hits in CI)

- Table-driven: brand/DOB/country validation, OTP race buffer,
  step-resume matrix, locator fallback order, log PAN-scrub assert.
- Fixture: local HTML fixture page exercising the full
  signup→billing→keys flow through the real driver (headless shell).
- mail.WaitForOTP reuse covered by existing mail tests; hardened
  timeout path gets a unit test with injected clock/poller.

## 11. Pitfalls (from grand plan, enforced here)

1. Slug↔email match asserted at run start.
2. OTP waiter starts with page load (race buffer).
3. DOB declared per profile; selects-first.
4. Country flag + column; USA default.
5. max_parallel default 1.
6. Post-submit OTP challenge = expected branch, not failure.
7. Mask secrets pre-screenshot; PAN-scrub log test.
8. Backend bugs are platform states (retryable/blocked), never our bug.
