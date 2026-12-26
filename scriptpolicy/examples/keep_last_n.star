# Keep the most recent N tool results full and mask older ones, with a
# placeholder naming the tool and its arguments so the agent can call it
# again. Like the compiled policies, it leaves the latest turn alone.

N = 3

def decide(req):
    args = {}
    for r in req.rows:
        if r.kind == "tool_use":
            args[r.call_id] = r.input
    older = [r for r in req.rows if r.kind == "tool_result" and r.step < req.last_step]
    out = []
    for r in older[:max(len(older) - N, 0)]:
        text = "[masked: result of %s %s, about %d tokens. Call the tool again if you need it.]" % (
            r.tool_name, clip(args.get(r.call_id, ""), 200), r.tokens)
        if tokens(text) >= r.tokens:
            continue  # the placeholder would not save anything
        out.append({"row": r.id, "state": "masked", "text": text,
                    "reason": "older than the last %d tool results" % N})
    return out
