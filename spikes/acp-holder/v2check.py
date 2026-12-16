"""ACP v2 without a holder: kill the adapter mid-turn, resume in a new one, and
resend the prompt under the same idempotencyKey. Usage: v2check.py <empty dir>"""
import json, os, queue, subprocess, sys, threading, time

cwd = os.path.abspath(sys.argv[1])
PROMPT = ("Use the Bash tool to run exactly this command, once: date +%s%N >> made.txt")


class Adapter:
    def __init__(self):
        self.p = subprocess.Popen(["node", "node_modules/.bin/claude-agent-acp"], stdin=subprocess.PIPE,
                                  stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
        self.q, self.n, self.seen = queue.Queue(), 0, []
        threading.Thread(target=lambda: [self.q.put(json.loads(l)) for l in self.p.stdout], daemon=True).start()
        self.call("initialize", protocolVersion=2, info={"name": "spike", "version": "0"}, capabilities={})

    def send(self, m):
        self.p.stdin.write((json.dumps({"jsonrpc": "2.0", **m}) + "\n").encode())
        self.p.stdin.flush()

    def until(self, ok, limit=40):
        end = time.time() + limit
        while time.time() < end:
            try:
                m = self.q.get(timeout=0.2)
            except queue.Empty:
                continue
            self.seen.append(m)
            if ok(m):
                return m
        return None

    def call(self, method, **params):
        self.n += 1
        i = f"c{self.n}"
        self.send({"id": i, "method": method, "params": params})
        r = self.until(lambda m: m.get("id") == i and "method" not in m)
        if r is None or "error" in r:
            print("  ", method, "->", json.dumps(r)[:300])
        return (r or {}).get("result")

    def kinds(self, since=0):
        out = {}
        for m in self.seen[since:]:
            k = m.get("method", "reply")
            if k == "session/update":
                k = m["params"]["update"].get("sessionUpdate", "?")
            out[k] = out.get(k, 0) + 1
        return out


opts = [("model", "haiku"), ("mode", "default")]
a = Adapter()
sid = a.call("session/new", cwd=cwd, mcpServers=[])["sessionId"]
for c, v in opts:
    a.call("session/set_config_option", sessionId=sid, configId=c, type="id", value=v)
text = [{"type": "text", "text": PROMPT}]
print("prompt ->", a.call("session/prompt", sessionId=sid, prompt=text, idempotencyKey="k1"))
print("permission asked:", a.until(lambda m: m.get("method") == "session/request_permission") is not None)
a.p.kill()
time.sleep(3)

b = Adapter()
r = b.call("session/resume", sessionId=sid, cwd=cwd, mcpServers=[], replayFrom={"type": "start"})
b.until(lambda m: "replay_complete" in json.dumps(m), 10)
print("resumed:", r is not None, "replay:", b.kinds())
print("permission asked again:", any(m.get("method") == "session/request_permission" for m in b.seen))
for c, v in opts:
    b.call("session/set_config_option", sessionId=sid, configId=c, type="id", value=v)
n = len(b.seen)
print("same prompt, same key ->", b.call("session/prompt", sessionId=sid, prompt=text, idempotencyKey="k1"))
b.until(lambda m: False, 12)
print("after resending:", b.kinds(n))
print("command ran:", os.path.exists(cwd + "/made.txt"))
b.p.kill()
