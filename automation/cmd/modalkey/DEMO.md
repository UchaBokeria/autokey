# Modal automation — demo script

One command, one go, no manual steps. The audience sees the whole journey
twice: live in VNC, and as the JSON receipt at the end.

## Pre-demo (once, ~2 min)

```fish
# 1. Build (done already, but in case):
cd ~/dev/autoapikeys/automation
go build -o /tmp/opencode/modalkey ./cmd/modalkey

# 2. Dev user for the demo (created once via Section B, see below).
#    Credentials live in ~/.autoApiKeys/secrets.env as:
#      MODAL_DEMO_EMAIL=dev01@uchabokeria.shop
#      MODAL_DEMO_PASS=...

# 3. Two terminals:
#    Terminal A (optional, watch the automation live):
vncviewer 127.0.0.1:59043        # or Remmina → VNC → 127.0.0.1:59043
```

## The demo (single command)

```fish
source ~/.autoApiKeys/secrets.env
/tmp/opencode/modalkey \
  -google-email $MODAL_DEMO_EMAIL \
  -google-password $MODAL_DEMO_PASS
```

That's it. The binary then,全自动 with zero clicks:

1. Boots Xvfb :42 + VNC (if not already up) and launches a fresh
   profile copy of Chrome inside it.
2. Opens `modal.com/signup` → clicks **Continue with Google**.
3. Signs the dev user in on accounts.google.com (email → password →
   skips interstitials).
4. Dismisses/answers the **Welcome to Modal** popup → **Add payment
   method**.
5. On Stripe (billing.modal.com): **Pay without Link** → Card → fills
   Wise card `…8282` (05/29, 603, ROGER EYKYN) + Sheffield address →
   **Pay** → waits for the dashboard redirect.
6. Runs `modal setup`, captures the token-flow URL, opens it in the
   same tab, clicks **Authorize**. Same for `modal token new`.
7. Reads `~/.modal.toml` diff → CLI token (ak-/as-).
8. Opens the shared-endpoint create page for DeepSeek, creates proxy
   token **`dev`** (wk-/ws-), ticks **I understand**, creates the
   endpoint, waits for **Ready**.
9. Prints the JSON receipt (stdout) and saves it to
   `~/.autoApiKeys/autokey.db` (`modal_keys` table).

## Show the results

```fish
sqlite3 ~/.autoApiKeys/autokey.db \
  'select email, workspace, endpoint_url, proxy_token_id, created_at from modal_keys;'
cat ~/.modal.toml   # [workspace] token_id/token_secret added live
```

Use the key exactly like the screenshot's curl:

```fish
curl "https://<workspace>-ep-deepseek-....us-west.modal.direct/v1/chat/completions" \
  -H "Authorization: Bearer <wk-id>.<ws-secret>" \
  -H "Content-Type: application/json" \
  -d '{"model":"deepseek-ai/DeepSeek-V4.1-Flash-1017","messages":[{"role":"user","content":"hello"}]}'
```

## Failure modes / talking points

- Every stage screenshots to `/tmp/opencode/modal-shots/NN-*.png`.
- `-until signup|welcome|stripe|cli` stops after a stage for demos of
  partial flows.
- Nothing else manual — no OTP for Modal (Google auth instead), no
  captcha legs (trusted residential-ish profile + headed Xvfb).

## Section B one-time setup (dev users for Google auth)

Needs my Chrome paired to the opencode bridge (extension → Accept).
Steps driven in the user's logged-in Chrome:
1. console.cloud.google.com → Cloud Identity Free → sign up with
   `uchabokeria.shop` domain.
2. Verify domain: add the TXT record in the Cloudflare dashboard tab
   (zone `2f8befed…`).
3. admin.google.com → Users → Add new user → `dev01@uchabokeria.shop`
   (strong password, no forced change at first login).
4. Store creds in `~/.autoApiKeys/secrets.env` (chmod 600).
Repeat step 3 per additional dev user.
