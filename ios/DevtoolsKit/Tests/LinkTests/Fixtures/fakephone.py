"""A stand-in for `devtools phone` that follows docs/mobile-protocol.md, for
the tests of Link. sshd runs it as the forced command of a key:

    fakephone.py <directory> <device>          the phone's own key
    fakephone.py <directory> --pairing <id>    the throwaway key

What it is to do lies in files of the directory, which the tests write:

    cut         a point: the ssh connection is killed there, once
    revoked     the device is removed
    no-server   no devtools server runs
    busy        so many channels are refused with "busy"
    version     the number of the ready line

and what it did, a line for each, in `done`.
"""

import base64, fcntl, hashlib, json, os, signal, struct, subprocess, sys, time

DIR = sys.argv[1]
OUT, IN = sys.stdout.buffer, sys.stdin.buffer
CONVERSATION = "3f0c2a7e-5b1d-4c8a-9e6f-0a1b2c3d4e5f"


def path(name):
    return os.path.join(DIR, name)


def text(name):
    try:
        with open(path(name)) as f:
            return f.read().strip()
    except FileNotFoundError:
        return ""


def locked(f):
    with open(path("lock"), "w") as l:
        fcntl.flock(l, fcntl.LOCK_EX)
        return f()


def did(*what):
    with open(path("done"), "a") as f:
        f.write(" ".join(str(w) for w in what) + "\n")


def point(name):
    """Kills the ssh connection when the test asked for it here."""

    def take():
        if text("cut") != name:
            return False
        os.remove(path("cut"))
        return True

    if not locked(take):
        return
    did("cut", name)
    pid = os.getppid()
    while pid > 1:
        ppid, comm = subprocess.check_output(["/bin/ps", "-o", "ppid=,comm=", "-p", str(pid)], text=True).split(None, 1)
        if "sshd" in comm:
            os.kill(pid, signal.SIGKILL)
            time.sleep(30)
            sys.exit(1)
        pid = int(ppid)
    did("no sshd above")
    sys.exit(1)


def say(line):
    OUT.write(line.encode() + b"\n")
    OUT.flush()


def fail(code, words):
    say("devtools-phone-error %s %s" % (code, words))
    sys.exit(1)


def send(t, id=None, half=False, **m):
    m["t"] = t
    if id is not None:
        m["id"] = id
    b = json.dumps(m).encode()
    b = struct.pack(">I", len(b)) + b
    if half:
        OUT.write(b[: len(b) // 2])
        OUT.flush()
        return
    OUT.write(b)
    OUT.flush()


def recv():
    n = IN.read(4)
    if len(n) < 4:
        sys.exit(0)
    b = IN.read(struct.unpack(">I", n)[0])
    return json.loads(b)


def bridge():
    if text("no-server"):
        say("devtools-bridge-error no-server no devtools server answers")
        sys.exit(1)
    say("devtools-bridge-ready 1")
    hello = recv()
    did("hello", hello["kind"], ",".join(sorted(hello.get("caps", []))), "env" in hello or "tty" in hello or "agent" in hello)
    point("bridge:hello")
    send("welcome", gen=1, version="1", caps=["catalog", "agents", "stateget", "view-passive"], boot="b", host="atlas", pid=1, client="c1", clients=1)
    point("bridge:welcome")
    rev = 7
    agents = [{"pane": "p1", "tab": "t1", "session": "s1", "kind": "ai", "status": "working", "title": "one"}]

    def snapshot(id=None):
        send("state.snapshot", id, rev=rev, sessions=[], tabs=[], panes=[], agents=agents)

    def delta(status):
        agents[0]["status"] = status
        send("state.delta", rev=rev, changes=[{"op": "put", "kind": "agent", "id": "p1", "value": agents[0]}])

    snapshot()
    point("bridge:snapshot")
    while True:
        m = recv()
        t, id = m["t"], m.get("id")
        if t == "ping":
            send("pong")
        elif t == "state.get":
            did("state.get")
            snapshot(id)
        elif t == "ai.search":
            # The words of the search say what is to happen first.
            for word in m["text"].split():
                if word == "gap":
                    rev += 1
                elif word == "silence":
                    time.sleep(60)
                elif word == "die":
                    sys.exit(0)
                elif word == "err":
                    send("err", id, code="invalid", text="no such search")
                else:
                    rev += 1
                    delta(word)
            point("bridge:asked")
            send("ok", id, machine="atlas", conversations=[])
        elif t == "catalog.watch":
            send("catalog.item", id, items=[{"kind": "worktree", "project": "shop", "worktree": "main", "label": "shop/main", "path": "/w/shop/main"}])
            send("catalog.git", id, path="/w/shop/main", git={"changes": 2, "branch": "main"})
            send("catalog.error", id, path="/other", text="permission denied")
            send("catalog.done", id)
        elif t == "view.set":
            did("view.set", m.get("pane"), m.get("passive", False), m.get("cols", 0), m.get("rows", 0), m.get("clipboard", False))
            if m["pane"] == "p9":
                send("err", id, code="no-pane", text="no pane p9")
                continue
            if m.get("cols") == 999:
                send("err", id, code="invalid", text="no such size")
                continue
            # A frame of the view before, still on its way.
            send("frame", pane=m["pane"], seq=99, cols=1, rows=1, full=False, lines=[{"y": 0, "s": "old"}])
            send("view.ok", id, session=m["session"], dir="/w", tab="t1", panes=[m["pane"]])
            send("frame", pane=m["pane"], seq=1, cols=80, rows=2, full=True, more=True, lines=[{"y": 0, "s": "first"}])
            send("frame", pane=m["pane"], seq=1, cols=80, rows=2, full=True, lines=[{"y": 1, "s": "second"}], cursor={"x": 3, "y": 1, "visible": True})
            send("frame", pane="p7", seq=1, cols=80, rows=2, full=True, lines=[])
            if m.get("clipboard"):
                send("event.clipboard", pane=m["pane"], data=base64.b64encode(b"copied").decode())
        elif t.startswith("input.") or t in ("pane.scroll", "view.clear", "catalog.stop"):
            m.pop("t")
            if len(m.get("text", "")) > 40:
                m["text"] = "%d %s" % (len(m["text"].encode()), hashlib.sha256(m["text"].encode()).hexdigest()[:8])
            did(t, json.dumps(m, sort_keys=True))
            if t == "input.key" and m.get("key") == "flood":
                for i in range(2, 2002):
                    send("frame", pane=m["pane"], seq=i, cols=80, rows=2, full=False, lines=[{"y": 0, "s": str(i)}])
        elif id is not None:
            send("err", id, code="unsupported", text="")


def relay(conversation):
    if conversation == "00000000-0000-4000-8000-000000000000":
        fail("no-host", "no host runs it")
    ready()
    seq = 5
    items = [{"id": "i1", "turn": "t", "type": "user", "state": "done", "text": "hello"}]
    sent = {}
    late = []

    def event(kind, **m):
        nonlocal seq
        seq += 1
        send("ai.event", event=dict(m, seq=seq, kind=kind))

    def state(id, m):
        did("ai.state", m.get("limit", 0), m.get("bytes", 0))
        send("ok", id, state={"id": conversation, "seq": seq, "status": "idle", "harness": "claude", "items": items, "requests": []}, cut=["i1"])

    while True:
        m = recv()
        t, id = m["t"], m.get("id")
        if t == "ai.hello":
            did("ai.hello", m["role"])
            point("relay:hello")
            named = conversation if conversation == CONVERSATION else CONVERSATION
            send("ok", id, version=1, conversation=named, gen=1, harness="claude", features=["state-limit", "client-id", "request-token"])
            point("relay:welcome")
        elif t == "ai.watch":
            send("ok", id)
            # Two events before the state is asked for: they are in it.
            event("title", title="early")
            point("relay:watch")
        elif t == "ai.state":
            state(id, m)
            # One that is in the state already, sent after it.
            send("ai.event", event={"seq": seq, "kind": "title", "title": "again"})
            point("relay:state")
        elif t == "ai.turn":
            did("ai.turn")
            send("ok", id, status="idle", turn="")
        elif t == "ai.send":
            point("relay:send")
            client = m.get("client", "")
            if not client or client not in text("sent").split():
                with open(path("sent"), "a") as f:
                    f.write(client + "\n")
                did("sent", client)
            point("relay:sent")
            words = m["text"].split()
            for w in words:
                if w == "gap":
                    seq += 1
                elif w == "resync":
                    event("resync")
                elif w == "strange":
                    event("something-new")
                elif w == "rewind":
                    event("rewind", rewind={"item": "i1"})
                elif w == "ended":
                    event("status", status="ended")
                elif w == "many":
                    for i in range(3000):
                        event("title", title=str(i))
                elif w == "die":
                    sys.exit(0)
                else:
                    event("title", title=w)
            send("ok", id, ref="ref-" + client)
            point("relay:ok")
        elif t == "ai.item":
            whole = json.dumps({"id": m["item"], "type": "agent", "state": "done", "text": "x" * 100000}).encode()
            sum = hashlib.sha256(whole).hexdigest()
            at = m.get("offset", 0)
            part = whole[at : at + 30000]
            send("ok", id, item=m["item"], offset=at, total=len(whole), sum=sum, data=base64.b64encode(part).decode())
        elif t == "ai.cancel":
            did("ai.cancel", m["request"])
            send("ok", id)
        elif t == "ai.compact":
            pass  # never answered
        else:
            send("err", id, code="unsupported", text="not here")


def call(method):
    ready()
    point("call:ready")
    m = recv()
    if m["t"] != method:
        return send("err", m.get("id"), code="invalid", text="another word")
    if method != "info":
        point("call:asked")
    if method == "info":
        point("info:asked")
        send("ok", 1, protocol=1, version="1", machine="atlas", os="linux", device={"id": device(), "name": "iphone"}, methods=["info", "items"], notifies=True)
    elif method == "items":
        did("items", m.get("conversation"))
        send("ok", 1, items=[], first=0, segments=[], conversation={"id": m.get("conversation")})
    elif method == "worktree.add":
        did("worktree.add", m["branch"])
        point("call:done")
        if text("cut") == "call:half":
            send("ok", 1, half=True, path="/w/" + m["branch"], branch=m["branch"], created=True)
            time.sleep(0.2)
            point("call:half")
        send("ok", 1, path="/w/" + m["branch"], branch=m["branch"], created=True)
        point("call:ok")
    elif method == "push.test":
        did("start")
        time.sleep(0.5)
        did("stop")
        send("ok", 1, delivery={"state": "sent"})
    elif method == "image.put":
        if m["name"] == "refuse":
            return send("err", 1, code="invalid", text="not an image")
        b = IN.read(m["size"])
        did("image", len(b), hashlib.sha256(b).hexdigest())
        send("ok", 1, path="/s/" + m["name"])
    elif method == "image.get":
        b = b"\n\x00image" * 40000
        send("ok", 1, name="a.png", media_type="image/png", size=len(b))
        OUT.write(b if not m.get("index") else b[:100])
        OUT.flush()
    else:
        send("err", 1, code="unsupported", text="")


def enroll(pairing):
    ready()
    point("enroll:ready")
    m = recv()
    point("enroll:keys")
    if m["name"] == "nobody":
        return send("err", 1, code="invalid", text="no")
    challenge, sign = os.urandom(32), bytes(range(32))
    send("ok", 1, challenge=base64.b64encode(challenge).decode(), sign_key=base64.b64encode(sign).decode())
    point("enroll:challenge")
    p = recv()
    parts = [b"devtools-enroll-1", bytes.fromhex(pairing), bytes.fromhex(text("host")), bytes.fromhex(text("throwaway")),
             base64.b64decode(m["ssh_key"]), base64.b64decode(m["push_key"]), sign, challenge, m["name"].encode()]
    h = hashlib.sha256(b"".join(struct.pack(">I", len(x)) + x for x in parts)).digest()
    did("proof", h.hex(), p["signature"], m["name"], m["app"])
    point("enroll:proof")
    send("ok", 2)
    point("enroll:words")
    answer = text("answer")
    if answer == "no":
        send("enroll.refused", code="refused", text="you said no")
        return
    time.sleep(0.2)
    # The machine writes the key line, and only then says so.
    with open(path("authorized_keys"), "a") as f:
        blob = b"".join(struct.pack(">I", len(x)) + x for x in (b"ecdsa-sha2-nistp256", b"nistp256", base64.b64decode(m["ssh_key"])))
        f.write(text("line") + " ecdsa-sha2-nistp256 " + base64.b64encode(blob).decode() + " devtools:iphone\n")
    point("enroll:written")
    send("enroll.done", device=text("device"), name="iphone")


def device():
    return sys.argv[2]


def ready():
    # What a shell profile may write before.
    OUT.write(b"Welcome to atlas\nnot devtools-phone-ready 1\n")
    say("devtools-phone-ready " + (text("version") or "1"))


def main():
    words = os.environ.get("SSH_ORIGINAL_COMMAND", "").split(" ")
    if sys.argv[2] == "--pairing":
        if words != ["enroll"]:
            fail("usage", "enroll only")
        return enroll(sys.argv[3])

    def busy():
        n = int(text("busy") or 0)
        with open(path("busy"), "w") as f:
            f.write(str(max(0, n - 1)))
        return n > 0

    if text("revoked"):
        fail("revoked", "this phone was removed")
    if locked(busy):
        did("busy")
        fail("busy", "too many channels")
    did("channel", *words)
    if words[0] == "bridge":
        ready()
        bridge()
    elif words[0] == "relay":
        relay(words[1])
    elif words[0] == "call":
        call(words[1])
    else:
        fail("usage", "bridge, relay or call")


main()
