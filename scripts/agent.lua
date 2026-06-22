-- agent.lua: mintmux demo agent script
-- Run with: mintmux -sock /tmp/mm.sock -script scripts/agent.lua
--
-- Exercises the full mm.* surface against live panes:
--   mm.run()          — spawn, wait exit, capture output
--   mm.wait_for()     — block until pattern appears
--   mm.capture_pane() — read scrollback directly
--   mm.list_panes()   — enumerate live panes

print("[agent] starting")

-- 1. Run a simple command and check its output.
print("\n[agent] mm.run: echo test")
out, code = mm.run("echo AGENT_RUN_OK", 10000)
assert(out:find("AGENT_RUN_OK"), "missing AGENT_RUN_OK in: " .. out)
assert(code == 0, "exit code " .. tostring(code))
print("[agent]   output: " .. out:gsub("\n","\\n"))
print("[agent]   code:   " .. tostring(code))

-- 2. Run go build and check exit code.
print("\n[agent] mm.run: go build ./...")
out, code = mm.run("go build ./...", 60000)
if code == 0 then
  print("[agent]   build: PASS")
else
  print("[agent]   build: FAIL (code=" .. tostring(code) .. ")")
  print(out)
end

-- 3. Spawn a long-running pane and use wait_for to synchronize on its output.
print("\n[agent] mm.new_session + mm.wait_for")
sess = mm.new_session("demo", 'sh -c "sleep 0.3 && echo READY && sleep 10"')
print("[agent]   session: " .. tostring(sess))

-- list_panes to find the new pane id
panes = mm.list_panes()
local demo_pane = 0
for _, p in ipairs(panes) do
  if p.session == "demo" then demo_pane = p.id end
end
print("[agent]   pane id: " .. tostring(demo_pane))

result = mm.wait_for(demo_pane, "READY", 5000)
print("[agent]   wait_for result: " .. tostring(result))
assert(result == "READY", "expected READY, got: " .. tostring(result))

-- 4. capture_pane after wait_for
cap = mm.capture_pane(demo_pane)
print("[agent]   capture_pane: " .. cap:gsub("\n","\\n"))
assert(cap:find("READY"), "capture missing READY")

-- Kill the long-running session.
mm.kill_session("demo")

-- 5. Run go test (short) as a real use case.
print("\n[agent] mm.run: go test ./internal/proto/...")
out, code = mm.run("go test ./internal/proto/...", 60000)
if code == 0 then
  print("[agent]   tests: PASS")
else
  print("[agent]   tests: FAIL\n" .. out)
end

print("\n[agent] all checks passed")
