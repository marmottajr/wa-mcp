#!/usr/bin/env python3
"""Teste ponta a ponta das ferramentas de leitura (Etapa 3) pelo URL público.

Lê a chave de secrets/client_api_key e o URL de config.toml SEM os imprimir. Só imprime
metadados (códigos, contagens, latências, nomes de campos) — nunca conteúdo de mensagens,
nomes ou números. Uso: python3 deploy/scripts/e2e-read.py [caminho-da-chave]
"""
import json, os, re, subprocess, sys, time, urllib.request, urllib.error

key_path = sys.argv[1] if len(sys.argv) > 1 else os.environ.get("WA_MCP_API_KEY_FILE", "secrets/client_api_key")
tok = re.search(r"wamcp_k_[0-9a-f]{8}_[A-Za-z0-9_-]{43}", open(key_path).read()).group(0)
base = re.search(r'public_base_url\s*=\s*"([^"]+)"', open("config.toml").read()).group(1).rstrip("/")
NOTICE_KEYS = {"untrusted_content", "notice"}
FREE_FIELDS = {"text", "caption", "name", "display_name", "push_name", "sender_name", "chat_name", "file_name",
               "transcription", "snippet", "description", "last_message_preview", "about", "vcard", "question"}
_id = 0
fails = []


def rpc(method, params=None):
    global _id
    _id += 1
    body = json.dumps({"jsonrpc": "2.0", "id": _id, "method": method, "params": params or {}}).encode()
    req = urllib.request.Request(base + "/mcp", data=body, method="POST", headers={
        "Authorization": "Bearer " + tok, "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream", "MCP-Protocol-Version": "2025-06-18",
        "User-Agent": "wa-mcp-e2e/1"})
    t = time.time()
    try:
        with urllib.request.urlopen(req, timeout=60) as r:
            data = r.read()
    except urllib.error.HTTPError as e:
        return None, (time.time() - t) * 1000, "http_%d" % e.code
    ms = (time.time() - t) * 1000
    return json.loads(data), ms, None


def leaks(v, path="", inside=False):
    """Campos de texto livre fora de untrusted_content."""
    out = []
    if isinstance(v, dict):
        for k, x in v.items():
            if k in NOTICE_KEYS:
                continue
            if not inside and k in FREE_FIELDS and isinstance(x, str) and x:
                out.append(path + "." + k)
            out += leaks(x, path + "." + k, inside)
    elif isinstance(v, list):
        for i, x in enumerate(v[:50]):
            out += leaks(x, path + "[]", inside)
    return out


def call(name, args=None, expect=None):
    res, ms, err = rpc("tools/call", {"name": name, "arguments": args or {}})
    if err:
        fails.append(f"{name}: {err}")
        print(f"  {name:26s} {err}")
        return None
    r = res.get("result", {})
    sc = r.get("structuredContent") or {}
    code = sc.get("code") if r.get("isError") else ""
    lk = leaks(sc)
    summ = {k: (len(v) if isinstance(v, list) else (v if isinstance(v, (bool, int, float)) or k in ("state", "code") else "…"))
            for k, v in sc.items() if k not in NOTICE_KEYS}
    ok = (code == (expect or "")) and not lk
    if not ok:
        fails.append(f"{name}: code={code!r} leaks={lk[:3]}")
    print(f"  {'OK ' if ok else 'ERR'} {name:24s} {ms:7.0f} ms  {json.dumps(summ, ensure_ascii=False)[:160]}")
    return sc


res, ms, err = rpc("initialize", {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "e2e", "version": "1"}})
print(f"initialize: {err or 'ok'} {ms:.0f} ms, versão {res and res['result'].get('protocolVersion')}")
res, ms, _ = rpc("tools/list")
names = sorted(t["name"] for t in res["result"]["tools"])
print(f"tools/list: {len(names)} ferramentas ({ms:.0f} ms): {', '.join(names)}")

st = call("get_connection_status")
for k in ("alerts", "disk", "backup"):  # Etapa 5: operação lida pelo o agente
    if k not in (st or {}):
        fails.append("get_connection_status sem o campo " + k)
call("get_archive_stats")
chats = call("list_chats", {"limit": 100})
call("list_chats", {"type": "group", "limit": 5})
call("list_chats", {"query": "a", "limit": 5})
dm = next((c for c in chats["chats"] if c["type"] == "dm"), None) if chats else None
grp = next((c for c in chats["chats"] if c["is_group"]), None) if chats else None
if dm:
    call("get_chat", {"chat_jid": dm["chat_jid"]})
    lm = call("list_messages", {"chat_jid": dm["chat_jid"], "limit": 50})
    if lm and lm.get("next_cursor"):
        call("list_messages", {"chat_jid": dm["chat_jid"], "limit": 50, "cursor": lm["next_cursor"]})
    call("list_messages", {"chat_jid": dm["chat_jid"], "types": ["image", "video"], "limit": 20})
    call("list_messages", {"chat_jid": dm["chat_jid"], "since": "2020-01-01T00:00:00"}, expect="invalid_argument")
    if lm and lm["messages"]:
        ref = lm["messages"][0]["ref"]
        call("get_message", {"ref": ref, "include_revisions": True, "include_receipts": True})
        call("get_message_context", {"ref": ref, "before": 5, "after": 5})
    call("get_contact", {"jid": dm["chat_jid"]})
if grp:
    call("get_group_info", {"chat_jid": grp["chat_jid"], "include_history": True})
call("list_groups", {"limit": 10})
call("search_contacts", {"query": "a", "limit": 10})
for q in ["obrigado", "reuniao", "amanh*", "foto -video", '"bom dia"', "pix OR transferencia", 'body:* OR "']:
    call("search_messages", {"query": q, "limit": 20})
call("search_messages", {"query": "ok", "sort": "recent", "limit": 20})
up = call("get_updates", {"after_seq": 0, "limit": 50})
if up:
    call("get_updates", {"after_seq": up["last_seq"]})
# média: a imagem mais recente pronta e a nota de voz mais recente (com transcrição)
if dm:
    imgs = call("list_messages", {"chat_jid": dm["chat_jid"], "types": ["image"], "limit": 5})
    for m in (imgs or {}).get("messages", []):
        if m.get("media", {}).get("state") == "ready":
            gm = call("get_media", {"ref": m["ref"], "wait_seconds": 0})
            if gm and gm.get("download_url"):
                t = time.time()
                req = urllib.request.Request(gm["download_url"], headers={"User-Agent": "wa-mcp-e2e/1", "Range": "bytes=0-1023"})
                with urllib.request.urlopen(req, timeout=60) as r:
                    n = len(r.read())
                    print(f"  OK  GET download_url (Range)   {(time.time()-t)*1000:7.0f} ms  status={r.status} bytes={n}")
            call("get_media", {"ref": m["ref"], "delivery": "auto", "wait_seconds": 0})
            break
    voices = call("list_messages", {"chat_jid": dm["chat_jid"], "types": ["ptt"], "limit": 20})
    for m in (voices or {}).get("messages", []):
        md = m.get("media", {})
        if md.get("state") == "ready" and 0 < (md.get("duration_s") or 0) <= 40:
            tr = call("get_transcription", {"ref": m["ref"], "wait_seconds": 60})
            if tr:
                print(f"      transcrição: estado={tr.get('state')} modelo={tr.get('model')} língua={tr.get('language')} "
                      f"duração={tr.get('duration_s')}s caracteres={len(tr.get('untrusted_content', {}).get('text', ''))}")
            break
# --- critérios da Etapa 3 ---
print("\n[1] 200 mensagens com paginação e filtros")
big = sorted((c for c in chats["chats"]), key=lambda c: c.get("last_message_ts", {}).get("ts_ms", 0), reverse=True)
target = dm["chat_jid"]
seen, cur = set(), None
for _ in range(4):
    a = {"chat_jid": target, "limit": 50}
    if cur:
        a["cursor"] = cur
    p = call("list_messages", a)
    for m in p["messages"]:
        seen.add(m["ref"])
    cur = p.get("next_cursor")
    if not cur:
        break
one = call("list_messages", {"chat_jid": target, "limit": 200})
same = seen == {m["ref"] for m in one["messages"]}
print(f"      4×50 = {len(seen)} refs únicas; limit=200 devolve as mesmas: {same}")
if not same:
    fails.append("paginação 4x50 != 200")
sender = next((m["sender_jid"] for m in one["messages"] if not m["flags"]["from_me"]), None)
if sender:
    r = call("list_messages", {"chat_jid": target, "sender_jid": sender, "limit": 50})
    if any(m["sender_jid"] != sender for m in r["messages"]):
        fails.append("filtro sender_jid")
mid = one["messages"][100]["ts"]["iso"] if len(one["messages"]) > 100 else None
if mid:
    r = call("list_messages", {"chat_jid": target, "until": mid, "limit": 50})
    if any(m["ts"]["iso"] > mid for m in r["messages"]):
        fails.append("filtro until")

print("\n[1b] descarregar imagem, PDF e áudio por URL assinada; inline < 512 KiB")
def find_media(kinds, mime_pred=lambda m: True):
    for c in big[:60]:
        res, _, err = rpc("tools/call", {"name": "list_messages", "arguments": {"chat_jid": c["chat_jid"], "types": kinds, "limit": 50}})
        if err:
            continue
        for m in (res["result"].get("structuredContent") or {}).get("messages", []):
            md = m.get("media") or {}
            if md.get("state") == "ready" and mime_pred(md):
                return m
    return None
def fetch(url, rng=None):
    h = {"User-Agent": "wa-mcp-e2e/1"}
    if rng:
        h["Range"] = rng
    try:
        with urllib.request.urlopen(urllib.request.Request(url, headers=h), timeout=120) as r:
            return r.status, len(r.read())
    except urllib.error.HTTPError as e:
        return e.code, 0
for label, kinds, pred in (("imagem", ["image"], lambda md: True), ("PDF", ["document"], lambda md: md.get("mime") == "application/pdf"),
                           ("áudio", ["ptt", "audio"], lambda md: True)):
    m = find_media(kinds, pred)
    if not m:
        print(f"      {label}: nenhuma pronta encontrada"); fails.append(f"sem {label} pronta"); continue
    g = call("get_media", {"ref": m["ref"], "wait_seconds": 0})
    st, n = fetch(g["download_url"])
    ok = st == 200 and n == g["size_bytes"]
    print(f"      {label}: mime={g['mime']} tamanho={g['size_bytes']} GET={st} bytes={n} {'OK' if ok else 'ERR'}")
    if not ok:
        fails.append(f"download {label}")
    if g["size_bytes"] < 512 * 1024:
        gi = call("get_media", {"ref": m["ref"], "delivery": "auto", "wait_seconds": 0})
        if not gi.get("data_base64"):
            fails.append(f"inline {label}")

print("\n[2] single_use e Range")
m = find_media(["image"])
g = call("get_media", {"ref": m["ref"], "single_use": True, "wait_seconds": 0})
s1, _ = fetch(g["download_url"]); s2, _ = fetch(g["download_url"])
g2 = call("get_media", {"ref": m["ref"], "wait_seconds": 0})
s3, n3 = fetch(g2["download_url"], "bytes=0-99")
bad = fetch(g2["download_url"][:-3] + "AAA")[0]
print(f"      single_use: 1.ª={s1} 2.ª={s2}; Range 0-99: {s3} ({n3} bytes); token adulterado: {bad}")
if (s1, s2, s3, n3, bad) != (200, 403, 206, 100, 403):
    fails.append("single_use/Range/adulterado")

print("\n[3] lista de exclusão ativada sem redeploy (chat DM menos ativo, ~10 s)")
quiet = [c for c in chats["chats"] if c["type"] == "dm"][-1]["chat_jid"]
def cli(*a):
    return subprocess.run(["docker", "compose", "exec", "-T", "wa-mcp", "/wa-mcp", "chat", *a], capture_output=True, text=True).returncode
if cli("deny", quiet) == 0:
    try:
        r1 = call("get_chat", {"chat_jid": quiet}, expect="chat_denied")
        r2 = call("list_messages", {"chat_jid": quiet}, expect="chat_denied")
        lc = call("list_chats", {"limit": 100})
        vis = any(c["chat_jid"] == quiet for c in lc["chats"])
        print(f"      visível em list_chats: {vis}")
        if vis:
            fails.append("chat negado visível em list_chats")
        sc = call("search_contacts", {"query": quiet.split("@")[0][-6:]})
        if any(x.get("dm_chat_jid") == quiet for x in sc["contacts"]):
            fails.append("chat negado visível em search_contacts")
    finally:
        print(f"      repor: {'ok' if cli('allow', quiet) == 0 else 'FALHOU — repor à mão: wa-mcp chat allow'}")
    call("get_chat", {"chat_jid": quiet})
else:
    fails.append("CLI chat deny falhou")

call("request_history_backfill", {"chat_jid": dm["chat_jid"] if dm else "x@s.whatsapp.net"}, expect="disabled")
call("get_message", {"ref": "m_999999999"}, expect="not_found")
print("\nFALHAS:" if fails else "\nsem falhas", *fails, sep="\n  ")
