#!/usr/bin/env python3
"""Teste ponta a ponta do ENVIO (Etapa 4) pelo URL público — SÓ para o self-chat do dono.

Envios reais (mínimos, todos marcados "[teste wa-mcp]"): 1 texto, 1 edição, 1 reação, 1 imagem,
1 nota de voz (tom gerado). Tudo o resto (contactos, grupos, limites, kill switch) é dry-run ou
bloqueio antes do envio. NUNCA envia para contactos nem grupos.

Lê a chave de secrets/client_api_key e o URL de config.toml SEM os imprimir; não imprime JIDs,
números, nomes nem conteúdo. Uso: python3 deploy/scripts/e2e-send.py [--no-real]
"""
import hashlib, io, json, math, os, re, struct, subprocess, sys, time, uuid, wave, zlib
import urllib.request, urllib.error

REAL = "--no-real" not in sys.argv
tok = re.search(r"wamcp_k_[0-9a-f]{8}_[A-Za-z0-9_-]{43}", open(os.environ.get("WA_MCP_API_KEY_FILE", "secrets/client_api_key")).read()).group(0)
base = re.search(r'public_base_url\s*=\s*"([^"]+)"', open("config.toml").read()).group(1).rstrip("/")
UA = "wa-mcp-e2e/1"
_id = 0
fails = []


def http(url, data=None, method="POST", headers=None, timeout=120):
    h = {"User-Agent": UA}
    h.update(headers or {})
    req = urllib.request.Request(url, data=data, method=method, headers=h)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, r.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()


def rpc(method, params=None):
    global _id
    _id += 1
    st, body = http(base + "/mcp", json.dumps({"jsonrpc": "2.0", "id": _id, "method": method, "params": params or {}}).encode(),
                    headers={"Authorization": "Bearer " + tok, "Content-Type": "application/json",
                             "Accept": "application/json, text/event-stream", "MCP-Protocol-Version": "2025-06-18"})
    if st != 200:
        return {"_http": st}
    return json.loads(body)


SAFE = {"ok", "dry_run", "status", "duplicate", "recipient_kind", "limit_exempt", "code", "state", "marked",
        "duration_s", "retry_after_s", "method", "send_enabled"}


def call(name, args, expect="", label=""):
    t = time.time()
    res = rpc("tools/call", {"name": name, "arguments": args})
    ms = (time.time() - t) * 1000
    if "_http" in res:
        fails.append(f"{name}: http {res['_http']}")
        print(f"  ERR {label or name:34s} http {res['_http']}")
        return {}
    r = res.get("result", {})
    sc = r.get("structuredContent") or {}
    code = sc.get("code", "") if r.get("isError") else ""
    ok = code == expect
    if not ok:
        fails.append(f"{label or name}: esperado {expect!r}, veio {code!r}")
    summ = {k: v for k, v in sc.items() if k in SAFE}
    if isinstance(sc.get("details"), dict):
        summ["rule"] = sc["details"].get("rule")
    if "quota" in sc:
        summ["quota"] = sc["quota"]
    if "media" in sc and sc["media"]:
        summ["media"] = {"mime": sc["media"].get("mime"), "size": sc["media"].get("size_bytes")}
    print(f"  {'OK ' if ok else 'ERR'} {label or name:34s} {ms:6.0f} ms  {json.dumps(summ, ensure_ascii=False)[:190]}")
    return sc


def png(w=64, h=64):
    raw = b"".join(b"\x00" + b"".join(bytes((x * 4 % 256, y * 4 % 256, 160)) for x in range(w)) for y in range(h))
    def chunk(t, d):
        return struct.pack(">I", len(d)) + t + d + struct.pack(">I", zlib.crc32(t + d) & 0xffffffff)
    return b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", w, h, 8, 2, 0, 0, 0)) + \
        chunk(b"IDAT", zlib.compress(raw)) + chunk(b"IEND", b"")


def tone_wav(seconds=2, hz=440, rate=16000):
    b = io.BytesIO()
    with wave.open(b, "wb") as w:
        w.setnchannels(1); w.setsampwidth(2); w.setframerate(rate)
        amp = lambda i: 0.3 * (1 - abs(2 * i / (seconds * rate) - 1))  # envelope triangular → forma de onda visível
        w.writeframes(b"".join(struct.pack("<h", int(32767 * amp(i) * math.sin(2 * math.pi * hz * i / rate))) for i in range(seconds * rate)))
    return b.getvalue()


def upload(data, mime, fname, method):
    sha = hashlib.sha256(data).hexdigest()
    sc = call("create_upload", {"file_name": fname, "mime": mime, "size_bytes": len(data), "sha256": sha, "method": method}, label=f"create_upload ({method})")
    if not sc.get("upload_url"):
        return None
    if method == "put":
        st, _ = http(sc["upload_url"], data, "PUT", dict(sc.get("headers") or {}, **{"Content-Type": mime}))
    else:
        bd = "----wamcp" + uuid.uuid4().hex
        body = (f"--{bd}\r\nContent-Disposition: form-data; name=\"{sc.get('field') or 'file'}\"; filename=\"{fname}\"\r\n"
                f"Content-Type: {mime}\r\n\r\n").encode() + data + f"\r\n--{bd}--\r\n".encode()
        st, _ = http(sc["upload_url"], body, "POST", dict(sc.get("headers") or {}, **{"Content-Type": "multipart/form-data; boundary=" + bd}))
    print(f"      upload {method}: http {st}")
    if st not in (200, 201, 204):
        fails.append(f"upload {method}: http {st}")
        return None
    return sc["upload_id"]


rpc("initialize", {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "e2e-send", "version": "1"}})
st = rpc("tools/call", {"name": "get_connection_status", "arguments": {}})["result"]["structuredContent"]
own = st.get("own_jid", "")
print(f"estado={st.get('state')} send_enabled={st.get('send_enabled')} own_jid={'sim' if own else 'NÃO'}")
if not own or not st.get("send_enabled"):
    sys.exit("sem own_jid ou envio desligado")
own = own.split(":")[0].split("@")[0] + "@s.whatsapp.net"  # sem sufixo de dispositivo

# um DM e um grupo conhecidos — SÓ para dry-run (nunca impressos)
chats = rpc("tools/call", {"name": "list_chats", "arguments": {"limit": 50}})["result"]["structuredContent"].get("chats", [])
dm = next((c["chat_jid"] for c in chats if c.get("chat_jid", "").endswith("@s.whatsapp.net") and c["chat_jid"] != own), None)
grp = next((c["chat_jid"] for c in chats if c.get("chat_jid", "").endswith("@g.us")), None)

print("\n— quota e auditoria antes")
q0 = call("get_send_quota", {})
print("\n— validação e dry-run (nada é enviado)")
call("send_text", {"to": "Fulano de Tal", "text": "x", "dry_run": True}, "invalid_argument", "to = nome")
call("send_text", {"to": "status@broadcast", "text": "x", "dry_run": True}, "recipient_not_allowed", "to = status@broadcast")
call("send_text", {"to": "123@newsletter", "text": "x", "dry_run": True}, "recipient_not_allowed", "to = newsletter")
call("send_text", {"to": "999999999999999@g.us", "text": "x", "dry_run": True}, "not_found", "grupo inexistente")
if dm:
    call("send_text", {"to": dm, "text": "[teste wa-mcp] dry-run", "dry_run": True}, label="dry-run DM conhecido")
    call("mark_as_read", {"chat_jid": dm, "dry_run": True}, label="mark_as_read dry-run DM")
if grp:
    call("send_text", {"to": grp, "text": "[teste wa-mcp] dry-run", "dry_run": True}, label="dry-run grupo")
call("send_text", {"to": own, "text": "y" * 4097, "dry_run": True}, "invalid_argument", "texto > 4096")

print("\n— kill switch read_only (bloqueia antes do envio; desligado pela CLI)")
call("engage_kill_switch", {"mode": "read_only", "reason": "e2e etapa 4"}, label="engage_kill_switch read_only")
call("send_text", {"to": own, "text": "[teste wa-mcp] não deve sair", "dry_run": True}, "kill_switch_active", "envio com kill switch")
call("get_send_quota", {}, label="get_send_quota (KS ativo)")
off = subprocess.run(["docker", "compose", "exec", "-T", "wa-mcp", "/wa-mcp", "killswitch", "off"], capture_output=True, text=True)
print(f"      killswitch off (CLI): rc={off.returncode} {off.stdout.strip()[:60]}")

if REAL:
    print("\n— envios REAIS para o self-chat (marcados [teste wa-mcp])")
    crid = str(uuid.uuid4())
    s1 = call("send_text", {"to": own, "text": "[teste wa-mcp] 1/5 texto da Etapa 4 (pode apagar)", "client_request_id": crid}, label="send_text self-chat")
    s1b = call("send_text", {"to": own, "text": "[teste wa-mcp] 1/5 texto da Etapa 4 (pode apagar)", "client_request_id": crid}, label="send_text repetido (mesmo crid)")
    if s1b.get("message_id") != s1.get("message_id") or not s1b.get("duplicate"):
        fails.append("idempotência: repetido não devolveu o mesmo envio")
    ref = s1.get("ref")
    print(f"      ref devolvida: {'sim' if ref else 'NÃO'}")
    tgt = {"ref": ref} if ref else {"chat_jid": own, "message_id": s1.get("message_id")}
    call("edit_message", dict(tgt, text="[teste wa-mcp] 2/5 texto editado"), label="edit_message")
    call("react_to_message", dict(tgt, emoji="✅"), label="react_to_message")
    up = upload(png(), "image/png", "teste.png", "put")
    if up:
        call("send_media", {"to": own, "kind": "image", "source": {"upload_id": up}, "caption": "[teste wa-mcp] 4/5 imagem gerada"}, label="send_media imagem (PUT)")
    up = upload(tone_wav(), "audio/wav", "tom.wav", "multipart")
    if up:
        v = call("send_voice_note_audio", {"to": own, "source": {"upload_id": up}, "quoted": tgt}, label="send_voice_note_audio (multipart)")
    call("send_text", {"to": own, "text": "[teste wa-mcp] fim", "dry_run": True}, label="dry-run self-chat")

print("\n— quota e auditoria depois")
call("get_send_quota", {})
au = call("get_audit_log", {"limit": 40})
ents = au.get("entries", [])
agg = {}
for e in ents:
    k = (e.get("tool"), e.get("outcome"), e.get("block_reason") or "", e.get("limit_exempt") or "")
    agg[k] = agg.get(k, 0) + 1
for k, n in sorted(agg.items()):
    print(f"      {n:3d}× {k}")
leak = [e for e in ents if "content_preview" in e]
if leak:
    fails.append("content_preview fora de untrusted_content")
print("\n" + ("sem falhas" if not fails else "FALHAS:\n  " + "\n  ".join(fails)))
