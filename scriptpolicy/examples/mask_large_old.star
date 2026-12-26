# Mask tool results larger than SIZE tokens unless they come from the last
# K turns (steps). Small results and recent ones stay full.

SIZE = 300
K = 2

def decide(req):
    out = []
    for r in req.rows:
        if r.kind != "tool_result" or r.tokens <= SIZE:
            continue
        if r.step > req.last_step - K:
            continue  # one of the last K turns
        out.append(struct(
            row = r.id,
            state = "masked",
            text = "[masked: large result of %s, about %d tokens]" % (r.tool_name, r.tokens),
            reason = "over %d tokens and older than the last %d turns" % (SIZE, K),
        ))
    return out
