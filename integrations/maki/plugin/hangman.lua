-- hangman for maki: send the bash commands and web fetches that need vm-ops
-- through hangman.
--
-- - Before each bash call, `hangman route` decides from the [route] rules in
--   ~/.config/hangman/client.toml whether the command can run here. When it
--   can't, the call is denied before it runs, and before maki asks for
--   permission. The agent gets hangman's reason, which says how to run it
--   with `hangman run`. That covers a subagent's calls, and those made by
--   batch and code_execution.
-- - webfetch reaches its URL from here, so the URL is routed as `curl URL`.
-- - It fails closed: `hangman route --test` runs before every decision, and
--   when it fails, or hangman route can't decide, the call is denied, and the
--   agent is told why. maki itself fails open: it skips a layer that throws,
--   or that hasn't answered when its window closes, after 60 s, and the call
--   runs. So every error here is a denial, and hangman is stopped before the
--   window closes.
-- - maki stops a command at its timeout with SIGKILL, and the client's guard
--   withdraws its request then. So a call of hangman run or hangman wait gets
--   a timeout of a day, and the client stops by itself, once its --wait
--   passes: 90 s, or the 15 minutes that the <hangman> section and the reason
--   for a denial say to give. They say it, not HANGMAN_WAIT, which would reach
--   the commands no plugin sees too: one in a script file, and one typed with
--   `!`, which maki kills after 2 and 5 minutes. From code_execution a call has the script's
--   timeout, 30 s by default, unless the code gives it one: no layer can raise
--   it, so from there such a call is denied. hangman route says which commands
--   call them (waits), so one that only mentions them keeps its own timeout.
-- - The system prompt, a subagent's included, gets a <hangman> section: how to
--   use hangman, the routing rules and what vm-ops has (hangman tools). maki's
--   TUI asks for it before every prompt, but `maki -p`, `maki acp` and SDK mode
--   only when they start. So a section written while routing was broken says
--   what to do once it is fixed.
--
-- When this plugin doesn't load, maki runs without it, and says so for a few
-- seconds at most: the plugin routes nothing then. The README's "maki" section
-- has a backstop for that, which also labels the requests maki.
--
-- Install: link this directory as
-- ~/.local/share/maki/site/pack/hangman/start/hangman. HANGMAN_BIN names the
-- hangman binary (default: hangman on maki's PATH).

local function env(name, default)
  local value = maki.uv.os_getenv(name)
  return value and value ~= "" and value or default
end

local HANGMAN = env("HANGMAN_BIN", "hangman")
local ROUTE_TIMEOUT_MS = 10000
-- A broker that is off never answers, and maki waits for the section before it
-- starts: `maki -p` on every run. One that is on answers in milliseconds.
local TOOLS_TIMEOUT_MS = 3000
-- Longer than any request takes: the client's own limit, --wait, is the one that
-- counts.
local HANGMAN_CALL_SECS = 24 * 60 * 60

-- Runs hangman with args, for limit_ms at most: maki ends a job with the call
-- that started it, and every caller here ends soon after one times out. A job's
-- stdin is /dev/null, so when there is input, sh pipes it in; there is no shell
-- otherwise.
local function hangman(args, limit_ms, input)
  if limit_ms <= 0 then
    return { error = "there was no time left to run it" }
  end
  local argv = { HANGMAN, table.unpack(args) }
  if input then
    argv = { "sh", "-c", 'input=$1; shift; printf %s "$input" | "$@"', "sh", input, table.unpack(argv) }
  end
  local id, start_err = maki.fn.jobstart(argv, { tail = 1024 })
  if not id then
    return { error = start_err }
  end
  local done, wait_err = maki.fn.jobwait(id, limit_ms)
  if not done then
    return { error = ("stopped after %.1fs: %s"):format(limit_ms / 1000, wait_err) }
  end
  return done
end

local function failure(r)
  if r.error then
    return r.error
  end
  local said = r.stderr:match("^%s*(.-)%s*$")
  return said ~= "" and said or "exit " .. r.exit_code
end

local function route_limit()
  return ROUTE_TIMEOUT_MS
end

-- Returns the function that says how long the next hangman call may take, for
-- a layer whose window closes in window_ms. That is 60 s for a call the model
-- makes, and what is left of the script's timeout for one from code_execution,
-- which ends then without a reason. A quarter is kept back, to answer in time.
local function within(window_ms)
  local function now()
    local sec, usec = maki.uv.gettimeofday()
    return sec * 1000 + usec // 1000
  end
  local ends = now() + window_ms * 3 // 4
  return function()
    return math.min(ROUTE_TIMEOUT_MS, ends - now())
  end
end

-- Runs the rules' own tests ([route.tests]). Returns nil when they pass, and
-- otherwise the lines that say why.
local function broken_rules(limit)
  local r = hangman({ "route", "--test" }, limit())
  if r.error then
    return "hangman route --test: " .. r.error
  end
  if r.exit_code == 0 then
    return nil
  end
  local lines = {}
  for line in (r.stdout .. "\n" .. r.stderr):gmatch("[^\n]+") do
    if line:find("%S") and line:sub(1, 3) ~= "ok " then
      lines[#lines + 1] = line
    end
  end
  if #lines == 0 then
    return "hangman route --test failed (exit " .. r.exit_code .. ") and printed nothing"
  end
  return table.concat(lines, "\n")
end

-- Asks hangman route where a command runs. Returns nil when it runs here, and
-- otherwise the reason it can't, which is written for the agent. When it runs
-- here, the second value says whether it waits for the operator: nil when
-- hangman is from before it could say.
local function refusal(args, limit, input)
  local broken = broken_rules(limit)
  if broken then
    return "Blocked by hangman: routing is not working, so no shell command and no web fetch can run "
      .. "until it is fixed. Tell the user. `"
      .. HANGMAN
      .. " route --test` failed:\n"
      .. broken
  end
  local r = hangman({ "route", "--json", table.unpack(args) }, limit(), input)
  local decision = (r.exit_code == 0 or r.exit_code == 1) and maki.json.decode(r.stdout)
  if type(decision) == "table" then
    if decision.to == "local" and r.exit_code == 0 then
      return nil, decision.waits
    end
    if decision.to == "hangman" or decision.to == "blocked" then
      -- hangman's reason gives the commands to run without --wait, which the other
      -- integrations' HANGMAN_WAIT makes up for. An agent copies them as they are.
      local reason = decision.reason and decision.reason:gsub("hangman run %-d", "hangman run --wait 15m -d")
      return reason or "Blocked by hangman: " .. decision.to
    end
  end
  return "Blocked by hangman: hangman route could not decide where this runs, so it was not run: " .. failure(r)
end

-- Has route judge every call of a tool, after the layers below this one. It
-- gets the input that would run, and returns the reason not to run it, or nil.
local function judge(tool, route)
  maki.api.set_slot("tool." .. tool .. ".input", function(prev, input, ctx)
    local ran, value, extra = pcall(function()
      local limit = within(ctx.deadline_ms)
      local changed, said = prev(input, ctx)
      if changed == nil and type(said) == "string" then
        return nil, said
      end
      input = changed or input
      local why = route(input, ctx, limit)
      if why then
        return nil, tostring(why) -- maki denies on a string alone
      end
      return input, said
    end)
    if not ran then
      return nil, "Blocked by hangman: its maki plugin failed, so this was not run. Tell the user. " .. tostring(value)
    end
    return value, extra
  end)
end

judge("bash", function(input, ctx, limit)
  local command = input.command
  if type(command) ~= "string" then
    return "Blocked by hangman: this bash call has no command for hangman route to read."
  end
  local why, waits = refusal({ "--bash", "-" }, limit, command)
  if why then
    return why
  end
  if waits == nil then
    return "Blocked by hangman: "
      .. HANGMAN
      .. " is older than its maki plugin: it can't say which commands wait for the operator. "
      .. "Tell the user to install hangman from the checkout that the plugin is in."
  end
  if waits then
    -- Calls made from code get their whole output.
    if ctx.output_mode == "full" then
      return "Blocked by hangman: hangman run and hangman wait don't run from code_execution, which stops a call "
        .. "after 30 seconds unless told otherwise, and the operator can take longer. Call the bash tool directly."
    end
    input.timeout = math.max(tonumber(input.timeout) or 0, HANGMAN_CALL_SECS)
  end
  return nil
end)

judge("webfetch", function(input, _, limit)
  local url = input.url
  if type(url) ~= "string" then
    return "Blocked by hangman: this web fetch has no URL for hangman route to read."
  end
  local why = refusal({ "--", "curl", url }, limit)
  return why and "maki fetches this URL from here, so hangman routed it as `curl " .. url .. "`.\n" .. why
end)

local USAGE = [[
Commands that need a protected environment run on another machine, not here, through hangman.
An operator reviews each request and approves or denies it, so every request waits for a person.

- Run a command there: hangman run --wait 15m -d 'what it is for and why' -- CMD ARG...
  There is no shell for -- CMD: globs, pipes and $VARS reach CMD as plain text.
- A pipeline, redirect or loop: hangman run --wait 15m -d '...' --bash - <<'EOF' ... EOF
- Keep local steps local: hangman run --wait 15m -d '...' -- kubectl ... -o json | jq '.items[].metadata.name'
- Send a local file with --aux FILE; it lands in the command's directory under its base name.
- Call hangman run with the bash tool itself, not from code_execution or a script file. With
  --wait 15m the call lasts until the operator has answered and the command has run, or 15
  minutes have passed, whatever timeout you give it; without --wait, 90 seconds. To go on with
  other work meanwhile, give it background: true, where the bash tool has that.
- Stopping a call of hangman run withdraws its request, if it is still pending.
- Exit 77: denied; the hangman: line gives the operator's reason. Don't resend the same request.
  Exit 75: not finished; run hangman wait ID --wait 15m. Exit 64: refused before review; fix the request.
  Exit 69: the broker is unreachable.
- A bash command or a webfetch that has to go through hangman is blocked here before it runs,
  with a reason.]]

-- Returns the <hangman> section, and whether routing works.
local function build_section()
  local broken = broken_rules(route_limit)
  if broken then
    return "<hangman>\nhangman routing was not working when this section was written: `"
      .. HANGMAN
      .. " route --test` failed, as below. While it fails, every bash command and every webfetch is blocked, "
      .. "with a reason that says so: tell the user then. Once a command runs, it is fixed: hangman route --rules "
      .. "then prints the routing rules, and hangman tools what a request finds there.\n"
      .. broken
      .. "\n\n"
      .. USAGE
      .. "\n</hangman>",
      false
  end
  local function output(args, limit_ms, advice)
    local r = hangman(args, limit_ms)
    if r.exit_code == 0 then
      return r.stdout:match("^(.-)%s*$")
    end
    return "(hangman " .. table.concat(args, " ") .. " failed: " .. failure(r) .. advice .. ")"
  end
  return "<hangman>\n"
    .. USAGE
    .. "\n\nRouting rules:\n"
    .. output({ "route", "--rules" }, ROUTE_TIMEOUT_MS, "")
    .. "\n\nWhat a request finds there (hangman tools):\n"
    .. output({ "tools" }, TOOLS_TIMEOUT_MS, "; run it before your first request")
    .. "\n</hangman>",
    true
end

-- The TUI asks for the section before every prompt, so each session's is kept,
-- once routing works.
local sections = {}
local function section(ctx)
  local session = ctx and ctx.session_id or ""
  if sections[session] then
    return sections[session]
  end
  local text, works = build_section()
  if works then
    sections[session] = text
  end
  return text
end

-- after_instructions, the end of the prompt, is only in the main agent's.
maki.api.register_prompt_hint({
  slot = "after_instructions",
  prompt = "system",
  content = function(ctx)
    return "\n\n" .. section(ctx) .. "\n"
  end,
})
maki.api.register_prompt_hint({ slot = "tool_usage", prompt = { "general", "research" }, content = section })
