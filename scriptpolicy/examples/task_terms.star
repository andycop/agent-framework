# Keep rows whose text mentions a term from the task; mask the other tool
# results and assistant messages. Terms are the task's words of five or more
# characters, lower-cased, minus a few common words. The task, the latest
# turn and the latest user question are left alone.

COMMON = ["about", "there", "their", "which", "would", "could", "should", "these", "those", "where", "please"]

def terms_of(text):
    out = []
    for w in re_findall(r"[A-Za-z0-9_.]{5,}", text, 50):
        w = w.lower()
        if w not in COMMON and w not in out:
            out.append(w)
    return out

def decide(req):
    rows = req.rows
    if not rows:
        return []
    task_msg = rows[0].msg
    last_user = -1
    for r in rows:
        if r.role == "user" and r.kind == "text":
            last_user = r.msg
    terms = terms_of(" ".join([r.text for r in rows if r.msg == task_msg]))
    out = []
    for r in rows:
        if r.msg == task_msg or r.msg == last_user or r.step == req.last_step:
            continue
        if r.kind != "tool_result" and r.kind != "text":
            continue
        low = r.text.lower()
        hit = [t for t in terms if t in low]
        if hit:
            out.append({"row": r.id, "state": "full", "reason": "mentions " + ", ".join(hit[:3])})
        elif r.tokens > 30:
            out.append({"row": r.id, "state": "masked",
                        "text": "[masked: %s %s with no task terms, about %d tokens]" % (r.role, r.kind, r.tokens),
                        "reason": "no term from the task"})
    return out
