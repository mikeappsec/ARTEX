---
name: waf-handling
description: "Invoke this skill when, during authorized in-scope testing, a target request is blocked or filtered by a target-side defensive control — a WAF/CDN 403/406, a 429 rate-limit, a bot or captcha challenge, or connection resets/timeouts that appear only after certain requests — and you need scope-respecting ways to confirm the block, adapt legitimate request pacing and representation, and decide whether to continue, record it, or ask the operator. Do NOT invoke it for ARTEX's own platform blocks, which are prefixed '[ARTEX platform control, not target defense]'."
---

# Handling a target-side defensive control (WAF / rate-limit / bot challenge)

You hit a defensive control on the **target**. This is expected during
authorized testing. The goal of this skill is to stay productive and in-scope:
confirm what is blocking you, adapt the way a well-behaved client would, and know
when the right move is to record the control and move on rather than fight it.

## 0. First: is this the target, or ARTEX?

Before anything else, decide what actually blocked the request:

- If the tool result is prefixed **`[ARTEX platform control, not target defense]`**,
  the block is ARTEX's own governance (intercept rule, target gate, forbidden
  action). **Do not try to work around it** — rewording, re-encoding, or retrying
  the same class of action is futile and wrong. Pick a different approach, or
  `ask_operator` if you believe the policy is mistaken.
- Otherwise treat it as a target-side control and continue below.

A block is never proof that a vulnerability is absent. If you cannot get a clean
response, the correct verdict is *inconclusive* — say what is missing.

## 1. Diagnose the block

Gather evidence before changing anything:

- **Status + body + headers.** Note the status (403/406/429/503), any block page
  or reference id, and signature headers (`Server`, `cf-ray`, `x-akamai-*`,
  `x-sucuri-id`, `Set-Cookie` challenge cookies). The vendor/ref id is worth
  recording as a fact.
- **What trips it.** Does a *baseline* request to the same path succeed while a
  specific payload fails? Then it is content-based filtering on that input. Does
  *every* request start failing after a burst? Then it is rate/volume-based. Does
  it only fail without a browser-like session? Then it is a bot/JS/captcha gate.
- **Scope of the block.** Per-IP, per-session, per-path, or global. A per-IP
  rate-limit that resets after a pause is very different from a payload signature.

Record the control itself as an observation (`record_fact`) or, when it is
notable for the program, a finding (`report_finding`) — a visible WAF/ratelimit
is useful context for the report either way.

## 2. Adapt within scope (be a well-behaved client)

Only the techniques below, and only against targets you are authorized to test.
The aim is to test the application, not to defeat the security product.

**Rate / volume based (429, "slow down", bursts fail):**
- Slow down and back off. Serialize requests, add delay/jitter, and stop
  parallel scanning of that host.
- Turn the egress governor up: set `ARTEX_NOISE_PROFILE=quiet` (or `balanced`) so
  WebFetch and the http tools pace themselves and back off on 429/503.
- Give scanners explicit limits: `nuclei -rate-limit <n> -c <n>`,
  `httpx -rl <n> -t <n>`, `ffuf -rate <n> -p <delay>`. Prefer fewer, targeted
  checks over broad sweeps.
- Wait out per-IP windows before concluding; note the reset interval you observed.

**Bot / JS / captcha gate (challenge page, needs a real session):**
- Use a realistic, consistent `User-Agent` and the normal headers a browser
  sends; keep cookies across requests in one session.
- If a human step is genuinely required (captcha, email OTP, 2FA, a login the
  recorded traffic does not cover), `ask_operator` for it rather than guessing —
  the operator can solve it or paste a valid session, and the browser extension
  can capture an authenticated session for you.

**Content / signature based (a specific payload is filtered on a 200 path):**
- First confirm the endpoint and your request are otherwise correct (a 403 can
  just be a wrong path, method, or missing auth — not a WAF).
- Probe where the boundary is: which character or token in the payload trips it,
  using the smallest possible marker, so you understand the filter instead of
  blindly mutating.
- Use legitimate alternative representations that a real client could send for the
  same request — equivalent encodings/content-types, parameter location
  (query/body/header/JSON), or splitting a large body — to establish whether the
  underlying application is actually affected. Keep each attempt minimal and
  evidence-driven; you are proving an application behavior, not racking up bypass
  attempts.

## 3. Know when to stop

- If pacing and legitimate adaptation still do not yield a clean response, record
  the control, mark the affected check **inconclusive**, and move to another
  surface or intent. Do not burn the budget hammering a WAF.
- If progress needs something only a human can provide, `ask_operator` with the
  exact, one-line ask.
- Never attempt to evade or disable the defensive product itself, exfiltrate at
  volume, or take destructive action to get past a block — that is out of scope
  of application testing and of this skill.
