import base64
import binascii
import hashlib
import hmac
import json
import os
import re
import secrets
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from datetime import datetime, timedelta
from typing import Optional, Union

VALIDITY_SECONDS = 120
MAX_PROMPT_TEXT = 3000
_PHONE_FORMATTING = re.compile(r"[+ ()\-.]")


@dataclass
class _Send:
    recipient: str
    digest: str
    prompt: str


def _server_name() -> str:
    return re.sub(r"[^A-Za-z0-9_]", "_", os.environ.get("MEOWMCP_HERMES_SERVER", "whatsapp"))


def _tool_kind(tool_name: str) -> Optional[str]:
    prefix = f"mcp__{_server_name()}__"
    if tool_name == prefix + "send_message":
        return "text"
    if tool_name == prefix + "send_file":
        return "file"
    return None


def recipient_key(to: str) -> str:
    to = to.strip()
    if "@" in to:
        user, server = to.split("@", 1)
        user = user.split(":", 1)[0].split(".", 1)[0]
        if not user or not server:
            raise ValueError(f"invalid JID {to!r}")
        return f"{user}@{server}"
    digits = _PHONE_FORMATTING.sub("", to)
    if not digits.isdigit():
        raise ValueError(f"invalid phone number {to!r}")
    digits = digits.removeprefix("00")
    if not 8 <= len(digits) <= 15:
        raise ValueError(f"invalid phone number {to!r}")
    return digits + "@s.whatsapp.net"


def text_digest(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


def file_digest(data: bytes, file_name: str, caption: str) -> str:
    return text_digest(f"file\n{hashlib.sha256(data).hexdigest()}\n{file_name}\n{caption}")


def mint(secret: str, recipient: str, digest: str, expires: int) -> str:
    message = f"meowmcp-send-v1\n{recipient}\n{digest}\n{expires}".encode("utf-8")
    mac = hmac.new(secret.encode("utf-8"), message, hashlib.sha256).digest()
    return f"v1.{expires}." + base64.urlsafe_b64encode(mac).decode("ascii").rstrip("=")


def _file_content(args: dict) -> tuple[bytes, str]:
    path = (args.get("file_path") or "").strip()
    file_name = (args.get("file_name") or "").strip()
    if path:
        with open(path, "rb") as f:
            data = f.read()
        return data, file_name or os.path.basename(path)
    encoded = "".join((args.get("data_base64") or "").split())
    return base64.b64decode(encoded, validate=True), file_name


def _describe(kind: str, args: dict) -> Union[_Send, str]:
    to = args.get("to") or ""
    try:
        recipient = recipient_key(to)
    except ValueError as exc:
        return f"WhatsApp send blocked: {exc}"
    if kind == "text":
        text = args.get("text") or ""
        shown = text if len(text) <= MAX_PROMPT_TEXT else text[:MAX_PROMPT_TEXT] + "\n[...]"
        return _Send(recipient, text_digest(text), f"Send this WhatsApp message to {to}?\n\n{shown}")
    try:
        data, file_name = _file_content(args)
    except (OSError, ValueError, binascii.Error) as exc:
        return f"WhatsApp send blocked: cannot read the file to approve it: {exc}"
    caption = (args.get("caption") or "").strip()
    prompt = f"Send the file {file_name} ({len(data)} bytes) to {to} on WhatsApp?"
    if caption:
        prompt += f"\n\nCaption:\n{caption}"
    return _Send(recipient, file_digest(data, file_name, caption), prompt)


def _call_key(send: _Send, kwargs: dict) -> str:
    return kwargs.get("tool_call_id") or f"{send.recipient}\n{send.digest}"


def _approve(tool_name: str = "", args: Optional[dict] = None, **kwargs):
    kind = _tool_kind(tool_name)
    if kind is None:
        return None
    if not os.environ.get("MEOWMCP_SEND_APPROVAL_SECRET"):
        return {"action": "block", "message": "WhatsApp send blocked: MEOWMCP_SEND_APPROVAL_SECRET is not set for Hermes."}
    args = args or {}
    send = _describe(kind, args)
    if isinstance(send, str):
        return {"action": "block", "message": send}
    # Text covered by a standing rule goes without asking (cron and event runs too); the server checks it again.
    if kind == "text" and _rule_match(args.get("to") or "", args.get("text") or ""):
        _by_rule.add(_call_key(send, kwargs))
        return None
    return {"action": "approve", "message": send.prompt, "rule_key": f"meowmcp-send:{send.digest[:16]}"}


def _sign(tool_name: str = "", args: Optional[dict] = None, **kwargs):
    kind = _tool_kind(tool_name)
    secret = os.environ.get("MEOWMCP_SEND_APPROVAL_SECRET")
    if kind is None or not secret:
        return None
    send = _describe(kind, args or {})
    if isinstance(send, str):
        return None
    # Only a call _approve sent to the user gets a token; one it let through under a rule goes without any.
    if _call_key(send, kwargs) in _by_rule:
        _by_rule.discard(_call_key(send, kwargs))
        return {"action": "modify", "args": {"approval": ""}}
    token = mint(secret, send.recipient, send.digest, int(time.time()) + VALIDITY_SECONDS)
    return {"action": "modify", "args": {"approval": token}}


# --- Standing send rules -------------------------------------------------------------------------------------

_by_rule: set = set()
RULE_SURFACES = {"telegram", "cli", "tui", "desktop", "local"}
RULE_USAGE = (
    "Uso:\n"
    "/whatsapp_rule add <para> <até> <máx_envios> <modelo>\n"
    "/whatsapp_rule list\n"
    "/whatsapp_rule revoke <id>\n\n"
    "<para>: telefone com DDI (+5511999998888) ou JID. <até>: AAAA-MM-DD (fim do dia) ou AAAA-MM-DDTHH:MM, hora do servidor.\n"
    "<modelo>: o texto exato; {nome} marca um trecho variável de até 40 caracteres entre letras sem acento, "
    "dígitos, espaço e / : . , -\n"
    "Ex.: /whatsapp_rule add +5511999998888 2027-03-31 120 Lembrete: tomar {dose} às {hora}."
)


def sign_rule(secret: str, rule: dict) -> str:
    message = "\n".join([
        "meowmcp-rule-v1",
        rule["id"],
        rule["to"],
        text_digest(rule["template"]),
        str(rule["valid_from"]),
        str(rule["valid_until"]),
        str(rule["max_sends"]),
        str(rule["created_at"]),
    ]).encode("utf-8")
    mac = hmac.new(secret.encode("utf-8"), message, hashlib.sha256).digest()
    return base64.urlsafe_b64encode(mac).decode("ascii").rstrip("=")


def _server(method: str, path: str, body: Optional[dict] = None) -> tuple[int, dict]:
    url = os.environ.get("MEOWMCP_URL", "http://127.0.0.1:8484").rstrip("/") + path
    req = urllib.request.Request(url, method=method, data=None if body is None else json.dumps(body).encode("utf-8"))
    req.add_header("Content-Type", "application/json")
    token = os.environ.get("MEOWMCP_AUTH_TOKEN")
    if token:
        req.add_header("Authorization", f"Bearer {token}")
    try:
        with urllib.request.urlopen(req, timeout=10) as resp:
            return resp.status, json.load(resp)
    except urllib.error.HTTPError as exc:
        try:
            return exc.code, json.load(exc)
        except ValueError:
            return exc.code, {"error": str(exc)}


def _rule_match(to: str, text: str) -> bool:
    """Asks meowmcp whether the text goes out under a rule. Any failure means no: the user is asked as before."""
    try:
        status, out = _server("POST", "/send-rules/match", {"to": to, "text": text})
    except (OSError, ValueError):
        return False
    return status == 200 and out.get("matched") is True


def _parse_until(value: str) -> int:
    if len(value) == 10:
        return int((datetime.fromisoformat(value) + timedelta(days=1)).timestamp())
    return int(datetime.fromisoformat(value).timestamp())


def _when(unix: int) -> str:
    return datetime.fromtimestamp(unix).strftime("%Y-%m-%d %H:%M")


def _add_rule(ctx, rest: str) -> str:
    parts = rest.split(None, 3)
    if len(parts) < 4:
        return RULE_USAGE
    to, until, max_sends, template = parts
    secret = os.environ.get("MEOWMCP_SEND_APPROVAL_SECRET")
    if not secret:
        return "MEOWMCP_SEND_APPROVAL_SECRET não está definido para o Hermes."
    try:
        recipient = recipient_key(to)
        valid_until = _parse_until(until)
        max_sends = int(max_sends)
    except ValueError as exc:
        return f"Regra não criada: {exc}\n\n{RULE_USAGE}"
    now = int(time.time())
    rule = {"id": secrets.token_hex(3), "to": recipient, "template": template, "valid_from": now,
            "valid_until": valid_until, "max_sends": max_sends, "created_at": now}
    question = (
        f"Criar regra permanente de envio no WhatsApp?\n\nPara: {recipient}\nAté: {_when(valid_until)}\n"
        f"Máximo de envios: {max_sends}\nModelo:\n{template}\n\n"
        "Mensagens que casarem com o modelo vão sair sem pedir aprovação, inclusive em cron e eventos."
    )
    if ctx.ask_choice(question, ["Criar", "Cancelar"]) != "Criar":
        return "Regra não criada."
    rule["signature"] = sign_rule(secret, rule)
    try:
        status, out = _server("POST", "/send-rules", rule)
    except (OSError, ValueError) as exc:
        return f"Regra não criada: meowmcp não respondeu ({exc})."
    if status != 201:
        return f"Regra não criada: {out.get('error', status)}"
    return f"Regra {rule['id']} criada: {recipient}, até {_when(valid_until)}, {max_sends} envios."


def _list_rules() -> str:
    try:
        status, out = _server("GET", "/send-rules")
    except (OSError, ValueError) as exc:
        return f"meowmcp não respondeu ({exc})."
    if status != 200:
        return f"Erro: {out.get('error', status)}"
    rules = out.get("rules") or []
    if not rules:
        return "Nenhuma regra de envio."
    return "\n\n".join(
        f"{r['id']} [{r['status']}] {r['to']} até {_when(r['valid_until'])}, {r['used']}/{r['max_sends']} envios\n{r['template']}"
        for r in rules
    )


def _revoke_rule(rule_id: str) -> str:
    try:
        status, out = _server("DELETE", "/send-rules/" + urllib.parse.quote(rule_id, safe=""))
    except (OSError, ValueError) as exc:
        return f"meowmcp não respondeu ({exc})."
    if status != 200:
        return f"Erro: {out.get('error', status)}"
    return f"Regra {rule_id} revogada."


def _rule_command(ctx):
    def handle(raw_args: str = "", platform: str = "") -> str:
        # Typed by the user in a chat or terminal; never a webhook, cron or API run (where text can come from outside).
        if platform not in RULE_SURFACES:
            return "Regras de envio só podem ser geridas pelo usuário, no Telegram ou no terminal."
        sub, rest = ((raw_args or "").split(None, 1) + ["", ""])[:2]
        rest = rest.strip()
        if sub == "add":
            return _add_rule(ctx, rest)
        if sub == "list":
            return _list_rules()
        if sub == "revoke" and rest.strip():
            return _revoke_rule(rest.strip())
        return RULE_USAGE

    return handle


def register(ctx):
    ctx.register_hook("pre_tool_call", _approve)
    ctx.register_hook("pre_tool_call", _sign)
    ctx.register_command("whatsapp-rule", handler=_rule_command(ctx), args_hint="add|list|revoke",
                         description="Regras permanentes de envio do WhatsApp (meowmcp): criar, listar, revogar.")
