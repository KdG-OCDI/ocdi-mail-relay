"""SMTP side: who may connect and log in, what may be sent, and handing the message to Graph."""

import asyncio
import hmac
import logging
import time
import warnings
from email.parser import BytesHeaderParser
from email.utils import getaddresses
from typing import Any, Protocol

from aiosmtpd.smtp import SMTP, AuthResult, Envelope, LoginPassword, Session

from .config import Config
from .graph import SendError

log = logging.getLogger("ocdi_mail_relay")


class Sender(Protocol):
    async def send(self, mime: bytes) -> None: ...


class RefusedMessage(ValueError):
    """The message breaks a relay rule; the client gets a 554."""


class RateLimiter:
    """Allows each user a number of messages per minute (fixed window)."""

    def __init__(self, per_minute: int) -> None:
        self._limit = per_minute
        self._windows: dict[str, tuple[float, int]] = {}

    def allow(self, user: str) -> bool:
        now = time.monotonic()
        start, count = self._windows.get(user, (now, 0))
        if now - start >= 60:
            start, count = now, 0
        if count >= self._limit:
            return False
        self._windows[user] = (start, count + 1)
        return True


def prepare(raw: bytes, mailbox: str, envelope: list[str]) -> bytes:
    """Check a message and make Graph send it to exactly the SMTP envelope recipients.

    Graph takes recipients from the To, Cc and Bcc headers, so envelope recipients missing there are
    added as a Bcc header, and header recipients missing from the envelope are refused.
    """
    if not envelope:
        raise RefusedMessage("no recipients")
    headers = BytesHeaderParser().parsebytes(raw)
    senders = getaddresses(headers.get_all("From", []))
    if len(senders) != 1 or senders[0][1].lower() != mailbox:
        raise RefusedMessage(f"From header must be {mailbox}")

    in_headers: set[str] = set()
    for name in ("To", "Cc", "Bcc"):
        for _, addr in getaddresses(headers.get_all(name, [])):
            if not addr or "@" not in addr:
                raise RefusedMessage(f"unreadable {name} header")
            in_headers.add(addr.lower())

    in_envelope: dict[str, str] = {}
    for rcpt in envelope:
        in_envelope.setdefault(rcpt.lower(), rcpt)
    if in_headers - in_envelope.keys():
        raise RefusedMessage("header recipient not in envelope")
    extra = [rcpt for key, rcpt in in_envelope.items() if key not in in_headers]
    if not extra:
        return raw
    return b"Bcc: " + ", ".join(extra).encode() + b"\r\n" + raw


def _user(session: Session) -> str:
    data = session.auth_data
    return data.login.decode(errors="replace").lower() if isinstance(data, LoginPassword) else ""


class Handler:
    """aiosmtpd handler hooks. aiosmtpd itself answers 530 to MAIL, RCPT and DATA without AUTH."""

    def __init__(self, cfg: Config, graph: Sender) -> None:
        self.cfg = cfg
        self.graph = graph
        self.rate = RateLimiter(cfg.rate_per_minute)

    def authenticate(
        self, server: SMTP, session: Session, envelope: Envelope, mechanism: str, auth_data: Any
    ) -> AuthResult:
        if not isinstance(auth_data, LoginPassword):
            return AuthResult(success=False, handled=False)
        user = auth_data.login.decode(errors="replace").lower()
        want = self.cfg.users.get(user)
        # Compare even for unknown users, so timing does not tell which usernames exist.
        ok = hmac.compare_digest(auth_data.password, (want or "\x00unknown-user").encode())
        if not (ok and want):
            peer: Any = session.peer
            log.warning("auth failed", extra={"ip": peer[0] if peer else "", "user": user})
            return AuthResult(success=False, handled=False)
        return AuthResult(success=True, auth_data=auth_data)

    async def handle_MAIL(
        self, server: SMTP, session: Session, envelope: Envelope, address: str, options: list[str]
    ) -> str:
        if address.lower() != self.cfg.mailbox:
            return f"550 5.7.1 Sender must be {self.cfg.mailbox}"
        envelope.mail_from = address
        envelope.mail_options.extend(options)
        return "250 OK"

    async def handle_RCPT(
        self, server: SMTP, session: Session, envelope: Envelope, address: str, options: list[str]
    ) -> str:
        if len(envelope.rcpt_tos) >= self.cfg.max_recipients:
            return "452 4.5.3 Too many recipients"
        envelope.rcpt_tos.append(address)
        envelope.rcpt_options.extend(options)
        return "250 OK"

    async def handle_DATA(self, server: SMTP, session: Session, envelope: Envelope) -> str:
        user = _user(session)
        raw = envelope.original_content or b""
        if not self.rate.allow(user):
            log.warning("rate limit", extra={"user": user})
            return "451 4.7.0 Too many messages, try again later"
        try:
            mime = prepare(raw, self.cfg.mailbox, envelope.rcpt_tos)
        except RefusedMessage as e:
            log.warning("message refused", extra={"user": user, "reason": str(e)})
            return f"554 5.6.0 {e}"

        start = time.monotonic()
        attrs = {"user": user, "recipients": len(envelope.rcpt_tos), "bytes": len(raw)}
        try:
            await asyncio.wait_for(self.graph.send(mime), timeout=60)
        except SendError as e:
            log.error("send failed", extra={**attrs, "error": str(e)})
            if not e.temporary:
                return "554 5.0.0 Microsoft Graph refused the message"
            return "451 4.4.0 Microsoft Graph unavailable, try again later"
        except TimeoutError:
            log.error("send failed", extra={**attrs, "error": "timeout"})
            return "451 4.4.0 Microsoft Graph unavailable, try again later"
        log.info("sent", extra={**attrs, "ms": round((time.monotonic() - start) * 1000)})
        return "250 OK"


class RelaySMTP(SMTP):
    """aiosmtpd's SMTP with an IP check before the greeting: other clients get 554 and are closed."""

    def __init__(self, handler: Handler) -> None:
        with warnings.catch_warnings():
            # Plain-text AUTH on purpose: the relay only listens on the private network and checks the IP.
            warnings.simplefilter("ignore")
            super().__init__(
                handler,
                hostname=handler.cfg.hostname,
                ident="ocdi-mail-relay",
                data_size_limit=handler.cfg.max_bytes,
                timeout=60,
                auth_required=True,
                auth_require_tls=False,
                auth_exclude_mechanism=["LOGIN"],
                authenticator=handler.authenticate,
            )
        self._refused = False

    def connection_made(self, transport: asyncio.BaseTransport) -> None:
        peer = transport.get_extra_info("peername")
        ip = peer[0] if peer else ""
        if not self.event_handler.cfg.allowed(ip):
            # The health check connects over loopback every 30 s: keep that out of the warnings.
            level = logging.DEBUG if ip in ("127.0.0.1", "::1") else logging.WARNING
            log.log(level, "connection refused", extra={"ip": ip})
            self._refused = True
            if isinstance(transport, asyncio.WriteTransport):
                transport.write(b"554 5.7.1 Client not allowed\r\n")
            transport.close()
            return
        super().connection_made(transport)

    def connection_lost(self, error: Exception | None) -> None:
        if not self._refused:
            super().connection_lost(error)
