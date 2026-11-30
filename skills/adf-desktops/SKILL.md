---
name: adf-desktops
description: Use when a task needs a real browser or computer rather than a plain fetch or API, such as sites that need clicking, forms, logins or JavaScript (flight and hotel search, web apps), comparing many websites, testing a web or Linux desktop app, or using a GUI app; and whenever the user mentions adf, desktops or computer use. Covers sizing the work to this computer's limits, running every desktop with its own subagent in parallel, keeping heavy pages from hanging a desktop, handing control to a human, and cleaning up. Needs the adf MCP server.
---

# Running adf desktops

adf gives you sandboxed Linux desktops (1280x800, Chromium and Firefox, Debian) through its MCP tools. Each desktop is an isolated microVM that starts in about a second, so use as many as the task needs and the computer allows. The user watches them all live in the adf console.

If the adf tools (`create_desktop`, `fleet_status` and the rest) are not available, tell the user to install adf from https://github.com/nDustyWind/agent-desktop-fleet and add `adf mcp` as an MCP server.

## 1. Plan the split

Break the task into independent pieces that can run at the same time, one desktop per piece. Examples:
- comparing 3 destinations on flights, hotels and things to do: 9 desktops (destination x aspect)
- testing a web app: one desktop per test account, role or feature area
- researching 6 products or vendors: one desktop each

Use one desktop for a single linear task. Don't create desktops you will not use. Give each a short, descriptive lowercase name (`seattle-flights`, `qa-checkout`) that is not already taken (`list_desktops`).

When every piece needs the same setup (a login, an app installed, a page reached after many steps), do it once, then copy that desktop instead of repeating the setup: `fork_desktop` makes running copies of a desktop as it is now, and `save_profile` keeps it as a profile that `create_desktop` (with `profile`) starts new desktops from. `list_profiles` shows profiles saved earlier, which may already hold the login you need. Logins themselves are for the user: ask them to log in in the console, then save the profile.

When the user wants a record of the work (a trajectory to replay, review or train on, or evidence of what was done), call `recording_start` on the desktop before acting and `recording_stop` after. Every action on it is then kept with the screen before and after it; pass `redact_text` when you will type passwords. Tell the user the recording ID, which `adf record export ID` saves as a zip.

## 2. Check the room

Call `fleet_status` before creating several desktops. It reports how many more fit right now ("room for N more") and the limits. Plan for no more than that number. If the task has more pieces than room, run them in waves: start what fits, and when one finishes, delete its desktop and start the next. Don't try to raise the limits yourself.

## 3. Run them in parallel

**Every desktop gets its own agent.** If you can start subagents (for example Claude Code's Agent tool), start one per desktop, all in one message so they run at the same time, and never let one agent drive two desktops. The agent owns its desktop from creation to report; you don't touch it while the agent works, and you keep your own context for combining the answers. A fast model (such as Sonnet in Claude Code) is usually enough for driving a desktop. Only if you cannot start subagents, drive the desktops yourself in turns: one action on each before the next round, rather than finishing one desktop before starting the next.

Give each subagent a complete brief, since it sees nothing else:
- its desktop name, and to create it with `create_desktop` if it does not exist (agents can create their own desktops at the same time without trouble)
- if the adf tools are deferred (Claude Code), to load them first in one call, for example `ToolSearch` with `select:mcp__adf__create_desktop,mcp__adf__browser_open,mcp__adf__browser_act,mcp__adf__browser_extract,mcp__adf__browser_eval,mcp__adf__browser_snapshot,mcp__adf__browser_close,mcp__adf__browser_tabs,mcp__adf__egress_flows,mcp__adf__screenshot,mcp__adf__click,mcp__adf__type_text,mcp__adf__press_key`, adding what its task needs
- to use only that desktop, and never create, delete or touch other desktops
- the goal and exactly which facts to bring back, in a few short lines
- a firm budget of about 25 actions: when it runs out, stop and report what it has, marking anything unconfirmed
- the currency, language or region the answer should use, if it matters
- not to log in, buy, send, post or delete anything unless the user asked for it, and to stop and report if it hits a login, captcha or payment
- to leave its desktop running when it finishes (you clean up)
- to report every tool error, hang or surprising result verbatim under an "Anomalies" heading, and "none" if there was none, so you can tell a failed desktop from a quiet one

### Web pages: use the browser tools

For anything in a web page, the `browser_*` tools are faster and more exact than screenshots and clicks, and they need fewer desktops, because one desktop runs many tabs at once:
- `browser_open` opens a tab and returns a text snapshot in which links, buttons and fields have refs such as `[ref=e12]`; `browser_act` clicks, fills, types, presses keys, selects or scrolls by ref and returns the new snapshot. Refs last until the page navigates; take a fresh `browser_snapshot` after that.
- `browser_extract` returns a page as text, markdown, links, or records (`selector` for the repeated item plus `fields` such as `{"title": "h2", "url": "a@href"}`). Use it instead of reading long snapshots.
- to scrape or check many URLs, call `browser_run` once with all of them (spread over one or more desktops) instead of opening tabs one by one. Each page gets its own isolated context unless `shared` is set.
- `isolated` (on `browser_open`) or `browser_context` gives a tab its own cookies, and optionally its own `proxy`. Use the default profile (no context) when a page needs a login the user made in the console.
- `browser_screenshot` captures only the page, when you need to see layout. Fall back to `screenshot` and `click` for anything outside the browser or when a page resists the tools (canvas apps, some captchas).
- close tabs you are done with (`browser_close`).

### Heavy pages

A desktop has little memory, which a page with dozens of ad and tracking scripts (news sites, video pages) can use up, and Chromium then stops answering. adf already runs Chromium lean (no site isolation, capped renderers). To keep a desktop alive:
- for ad-heavy pages call `egress_set` with `block_trackers: true` before opening them: the same page then uses about a fifth less memory and loads faster, with the same content (consent tools and CDNs are left alone). Through an upstream proxy, aliases of trackers are only caught with `cname_check: "doh"` (asks DNS-over-HTTPS through the proxy; `"local"` would show the names to the local DNS). `block_ip_literals: true` refuses bare-IP destinations unless `allow` matches: only for locked-down tasks, it breaks IP URLs
- load one heavy page at a time per desktop, and close its tab or context before the next; use more desktops (one agent each) rather than more tabs
- these pages never go idle: open them with `wait: "domcontentloaded"` or `"none"` instead of `load` or `networkidle`, then wait for what you need with `browser_eval` (it accepts several statements and top-level `await`, and returns the last value)
- images below the fold load when scrolled (the pages mark them lazy): to get them, scroll in steps inside one `browser_eval`, for example `for (let y = 0; y < document.documentElement.scrollHeight; y += 600) { scrollBy(0, 600); await new Promise(r => setTimeout(r, 250)) }`
- if `browser_open` reports the page did not load in time, the tab still exists and its ID comes back with the error (or is in `browser_tabs`): use it or close it, and don't open it again
- `fleet_status` shows each running desktop's memory and whether its browser answers, and an `attention` list for desktops nearly out of memory or hung: check it when a desktop stops responding
- if a browser call says the browser did not answer, or `fleet_status` says the browser is unresponsive, Chromium is stuck: delete that desktop and start a fresh one, rather than retrying
- `egress_flows` keeps only the last 200 connections of a desktop and does not say which context made them, so read it right after the page you care about loads
- positions from the page (`getBoundingClientRect`) are not screen positions: the browser's own toolbar adds about 87 pixels at the top, so use a screenshot to find where to `click`

### Proxies and network limits

When the user wants a desktop to go out through a proxy, to reach only some sites, or to be cut off from everything else, use `egress_set` on that desktop before the work: `proxies` (several rotate, with failover; `rotate: "round-robin"` for a new one per connection), `allow` and `deny` lists of hosts, IPs or ranges, and `strict` so nothing in the desktop gets out except through adf (it may restart the desktop once; do it first). Proxy logins stay on the host. `egress_status` shows the rules and failed proxies; `egress_flows` shows recent connections and why any were refused, which is where to look when a page will not load. Never put proxy passwords in commands run inside the desktop.

Driving tips worth passing on:
- every action returns a screenshot, so there is no need for a separate one; use `screenshot` with `wait_seconds` when a page is still loading
- `ctrl+l` then typing a URL is faster than clicking around; zooming out with `ctrl+minus` shows more of a long page
- websites see this computer's location, so they may show another currency or language: set the right one first (for Google Flights and Hotels, add `&curr=USD&hl=en&gl=us` or the right codes to the URL) instead of converting later
- `run_command` runs shell commands in the desktop: it can install Linux apps with `apt-get install -y`, then start them with `DISPLAY=:1 app &`

## 4. Hand over to a human when needed

For a login, captcha, two-factor code, payment or anything irreversible, don't guess. Tell the user which desktop needs them, and to open the console (`adf console` opens it; it is served at http://127.0.0.1:7400 by default), click that desktop and press Take control. Then wait for them by calling `screenshot` with `wait_seconds` 20 again and again (for up to about 5 minutes) until the screen shows they are done.

## 5. Report

When every desktop is done, combine the findings into one answer, usually a table plus a recommendation. Say which pieces failed or were blocked and why, instead of filling gaps with guesses.

## 6. Clean up

When the task is done, delete every desktop you created with `delete_desktop`, including any whose work failed, then call `fleet_status` to confirm the room is back. Keep them only if the user asked to, or if a human still has to finish something on one (say which). Never delete desktops you did not create unless the user asks.

## When something fails

- "not enough room on this computer": finish or delete one of your desktops first, or run fewer at once
- "no running desktop named ...": create it with `create_desktop` (or check the name with `list_desktops`)
- the very first `create_desktop` on a computer downloads and prepares the desktop image, which takes a minute or two; later ones take about a second
