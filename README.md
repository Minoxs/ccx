# ccx

Switch which Claude subscription account Claude Code uses.

Claude Code reads one login off disk and holds it. `ccx` saves each account you have logged into and swaps between them: `ccx use <name>` rewrites the on-disk login, so your next Claude Code session runs as that account. That much needs no proxy. Run the bundled proxy and point Claude Code at it and the switch goes live instead: the proxy carries every saved account's token and swaps which one it forwards per request, so you change accounts mid-session with no restart, and when one hits its rate limit it rolls to the next and hides the 429.

**Windows only for the autostart bits.** Everything else is plain Go and runs anywhere; `install` / `restart` / `uninstall` drive a Windows Scheduled Task.

## Install

Needs Go 1.24+.

```bash
go install github.com/Minoxs/ccx/cmd/ccx@latest
```

That drops a `ccx` binary in your `GOBIN`.

## Quick start

Accounts come from Claude Code itself. Log into one, save it, log into the next, save that one. `ccx add` snapshots whatever is logged in on disk right now.

```powershell
# log into an account in Claude Code, then:
ccx add work
# log into another account, then:
ccx add personal

ccx use personal          # rewrite the on-disk login; the next session is personal
ccx list                  # saved accounts, * marks the chosen one
```

Without the proxy that is the whole story: `ccx use` swaps the login and a fresh Claude Code picks it up. For live switching inside a running session, start the proxy and point Claude Code at it:

```powershell
ccx serve                 # start the proxy (leave it running)
ccx env | iex             # point THIS shell's Claude Code at the proxy
                          # (ccx env bash  for a POSIX shell)

ccx use personal          # now flips the live session mid-conversation
```

`ccx env` only affects the shell you run it in. Claude Code stays signed in with the login on disk, so **you need one there**, and `ccx use` writes it for you. `/status` shows that login; `ccx usage` shows which account is actually serving.

## How it works

With the proxy in front it is the only thing that talks to Anthropic. Claude Code sends it a request with the on-disk login's token, the proxy swaps that for the chosen account's token, makes sure the subscription OAuth capability is on it, and forwards it. Refresh tokens are single-use, so the proxy and a Claude Code session logged in on disk keep handing the account's latest token to each other: the proxy picks up a token Claude Code rotated before it refreshes, and writes the one it rotates back to `.credentials.json` when that account is the one logged in. If Anthropic rejects a token with a 401, the proxy refreshes it and replays the request once.

The proxy selects the account whose open 5h window resets soonest, so budget about to expire gets spent before it is lost. `ccx use <name>` overrides that until the chosen account's 5h window resets, then the proxy goes back to picking the soonest. Pick an account with no open window and the hold lasts through the window its next request opens. Rotation on a rate limit is a per-request fallback: if the selected account is cooling down the proxy serves from another one without repointing the selection. When every account is limited it parks on whichever resets soonest. A reset within five minutes is waited out in the proxy, past that Claude Code gets the 429 for that account and its own auto-continue picks the task back up after the reset.

Errors the proxy would otherwise swallow (a token refresh that fails, an upstream that rejects a prime) land in `~/.claude/switcher/proxy.log`, along with every change of the account actually serving requests. The autostart task runs with no console, so that file is where you look when an account stops serving.

## Commands

```
ccx login <name> [email] sign in to repair <name>, or add it as <email>
ccx add [name]           save the currently logged-in account as a profile
ccx list                 saved accounts, * on the chosen one
ccx current              the account logged in on disk right now
ccx use <name>           hold <name> until its 5h reset; a running proxy flips live
ccx rm <name>            delete a saved profile
ccx disable <name>...    take accounts out of the proxy's rotation
ccx enable <name>...     put accounts back in rotation
ccx burn [name...|--off] spend these accounts first until their weekly resets
ccx serve [--port N]     run the proxy; --autostart to stagger account windows
ccx usage                live per-account usage
ccx tokens               tokens used per account, and per day
ccx env [bash]           print the env vars pointing Claude Code at the proxy
ccx ping [-v]            exit 0 if the proxy is up
ccx install              start the proxy at logon (Windows Scheduled Task)
ccx restart              restart the installed proxy on the current binary
ccx uninstall            remove the logon task
```

## Login

I got tired of dropping everything to log an account back in, so when a profile's token goes stale, `ccx login` runs Claude Code's own sign-in and puts the new token in that profile. Your running sessions keep their login, and a running proxy picks up the new token by itself. The sign-in page opens with the profile's email filled in. Sign in as a different account and the profile stays as it was. **Needs `claude` installed.**

Give it an email and a name that is not saved yet, and it adds that account as a new profile without touching whatever is logged in on disk. The email is required for a new profile, so a typo in the name errors out instead of saving a stray one.

```powershell
ccx login dev
ccx login dev2 dev2+claude@mino.one
ccx use dev
```

## Usage

`ccx usage` asks Anthropic for each account's utilization through the same undocumented endpoint Claude Code's `/usage` hits. It does not send a message, so checking an idle account does not open its window. Since it's undocumented, expect it to break at some point. When the query fails for an account, that account is marked `CACHED` and shows the rate-limit headers from its last forwarded request instead.

Anthropic rate limits that endpoint, so the proxy asks at most once every ten minutes per account and answers from memory in between. A failed query waits its ten minutes too, unless the account gets a new token first, say from `ccx login`. `ccx usage`, the `ccx serve` bars and anything requesting `/api/oauth/usage` through the proxy all read the same answer. In `ccx usage` and the bars, the 5h and 7d numbers of an account serving requests still move with its responses. When a refresh fails, `ccx usage` keeps the last good numbers and marks them `STALE`. **Proxy only**, without it every `ccx usage` asks Anthropic.

Each account also shows when its refresh token dies. Refreshing doesn't push that date out, only a new sign-in does, so when it says `EXPIRING` run `ccx login <name>` before it gets there.

```powershell
ccx usage
```

In a terminal, `ccx serve` shows the same thing as live bars. An account serving requests moves as its responses come in, the idle ones catch up every ten minutes. The log lines go to `proxy.log`, and to stderr too when you redirect it. Pipe stdout somewhere and you get plain log lines instead of the bars.

```powershell
ccx serve
ccx serve 2> serve.log
```

## Tokens

The proxy counts the tokens of every response it forwards, split by account. Most of the total is usually cache reads, since Claude Code resends the whole conversation on every turn, so look at the columns before panicking. The graph is the last 30 days. `ccx serve` shows the last 24 hours, by the hour. **Proxy only.**

```powershell
ccx tokens
```

## Inactive accounts

I have more accounts than I want to spend from, so `ccx disable` marks some `(inactive)` in `ccx list` and `ccx usage`, and the proxy stops sending them anything, autostart primes included. A running proxy picks it up on the next request and the mark survives restarts. At least one account has to stay in rotation. **Proxy only**, a session running straight off the login on disk keeps using that account.

When Anthropic refuses an account's subscription, say because it dropped to the free tier, the proxy marks it inactive by itself.

`ccx enable` brings an account back without switching to it. `ccx use` and `ccx login` bring it back too.

```powershell
ccx disable work personal
ccx enable work
```

## Burn

`ccx use` is where you want to be. `ccx burn` is for accounts with weekly budget you know will go to waste: the proxy spends them ahead of the chosen account every time they have headroom, and falls back to the usual rotation while they are cooling down. Give it several and it picks among them like it picks among everything else, soonest 5h reset first, and only leaves the group when all of them are cooling down. Each one ends on its own when that account's weekly window resets. Running it again replaces the whole list. **Proxy only.**

```powershell
ccx burn personal         # spend personal first until its week resets
ccx burn personal work    # spend both before everything else
ccx burn                  # what is burning, and until when
ccx burn --off            # stop early
```

## Autostart

Anthropic resets a subscription's usage window five hours after its first request, so an idle account's budget is only budget once you have spent a request to open the window. `--autostart` sends each saved account a minimal priming request and staggers them by `5h / N`, so their windows reset at different times instead of all at once and you always have an account with headroom. During a burn the burning accounts are the ones spread out, `5h / burning` apart, and the others get primed in between so they are ready when the burning ones run out. An open window can't be moved, so after starting or stopping a burn some accounts sit idle for a bit while the spacing evens out. A request that needs one of them opens it anyway.

`ccx install` registers a logon task that runs `ccx serve --hidden --autostart`, so the proxy is up before you open Claude Code and no console window shows. **Windows only.** After rebuilding the binary, `ccx restart` repoints the task at it and cycles the proxy without a logout. `ccx uninstall` drops the task.

## Configuration

Everything has a working default. Set these only to change behaviour.

| variable | default | meaning |
|---|---|---|
| `CCX_PORT` | `8787` | proxy listen port, and where `ccx use` / `usage` / `ping` look for it |
| `CCX_UPSTREAM` | `https://api.anthropic.com` | backend the proxy forwards to |
| `CCX_AUTOSTART` | | `1` or `true` makes a bare `ccx serve` behave like `--autostart` |
| `CCX_OAUTH_BETA` | `oauth-2025-04-20` | the OAuth capability re-added to each forwarded request |
| `CCX_OAUTH_CLIENT_ID` | built-in | OAuth client id used to refresh account tokens |
| `CLAUDE_CONFIG_DIR` | `~/.claude` | where profiles, the chosen account, usage snapshots, token counts, and the log live |

## AI disclosure

This is entirely AI-written. It is a personal tool I built for myself and cleaned up enough to share, not production-ready software. I have read through it, but it holds real subscription tokens, so use it at your own risk.
