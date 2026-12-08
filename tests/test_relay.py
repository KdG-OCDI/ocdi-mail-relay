import asyncio
import base64
import ipaddress
import json
import smtplib
import threading
from collections.abc import Callable, Iterator
from dataclasses import dataclass, field, replace

import httpx
import pytest

from ocdi_mail_relay.config import Config, ConfigError, PlaceholderError, load_config
from ocdi_mail_relay.graph import GraphClient
from ocdi_mail_relay.relay import Handler, RelaySMTP

MAILBOX = "research-noreply@kdg.be"
USER = "keycloak"
PASSWORD = "a-long-test-password-123"
BASE_ENV = {
    "TENANT_ID": "tenant",
    "CLIENT_ID": "client",
    "CLIENT_SECRET": "secret",
    "MAILBOX": MAILBOX,
    "SMTP_USER_KEYCLOAK": PASSWORD,
    "TOKEN_URL": "https://login.test/tenant/token",
    "GRAPH_URL": "https://graph.test/v1.0",
}


@dataclass
class FakeGraph:
    """Plays Entra (token) and Graph (sendMail) and records what it got."""

    status: int = 0
    tokens: int = 0
    messages: list[str] = field(default_factory=list)
    paths: list[str] = field(default_factory=list)

    def __call__(self, request: httpx.Request) -> httpx.Response:
        if request.url.path.endswith("/token"):
            form = dict(x.split("=", 1) for x in request.content.decode().split("&"))
            if form.get("grant_type") != "client_credentials" or form.get("client_secret") != "secret":
                return httpx.Response(
                    401, json={"error": "invalid_client", "error_description": "bad secret"}
                )
            self.tokens += 1
            return httpx.Response(200, json={"access_token": "tok", "expires_in": 3600})
        if request.url.path.endswith("/sendMail"):
            if request.headers.get("authorization") != "Bearer tok":
                return httpx.Response(401)
            assert request.headers["content-type"] == "text/plain"
            mime = base64.b64decode(request.content).decode()
            self.paths.append(request.url.raw_path.decode())
            if self.status:
                return httpx.Response(self.status, json={"error": {"code": "Busy", "message": "try later"}})
            self.messages.append(mime)
            return httpx.Response(202)
        return httpx.Response(404)


@dataclass
class Relay:
    port: int
    graph: FakeGraph


@pytest.fixture
def start_relay() -> Iterator[Callable[..., Relay]]:
    loop = asyncio.new_event_loop()
    thread = threading.Thread(target=loop.run_forever, daemon=True)
    thread.start()
    servers: list[asyncio.Server] = []

    def start(**changes: object) -> Relay:
        cfg: Config = replace(load_config(BASE_ENV), **changes)  # type: ignore[arg-type]
        fake = FakeGraph()
        graph = GraphClient(cfg, httpx.AsyncClient(transport=httpx.MockTransport(fake)))
        handler = Handler(cfg, graph)
        server = asyncio.run_coroutine_threadsafe(
            loop.create_server(lambda: RelaySMTP(handler), "127.0.0.1", 0), loop
        ).result(5)
        servers.append(server)
        return Relay(server.sockets[0].getsockname()[1], fake)

    yield start
    for s in servers:
        loop.call_soon_threadsafe(s.close)
    loop.call_soon_threadsafe(loop.stop)
    thread.join(5)


def msg(sender: str, to: str) -> str:
    return f"From: KdG Research <{sender}>\r\nTo: {to}\r\nSubject: Test\r\n\r\nHello\r\n"


def send(relay: Relay, sender: str, to: list[str], body: str, password: str = PASSWORD) -> dict[str, object]:
    with smtplib.SMTP("127.0.0.1", relay.port, timeout=5) as c:
        c.login(USER, password)
        return dict(c.sendmail(sender, to, body))


def test_sends_through_graph(start_relay: Callable[..., Relay]) -> None:
    relay = start_relay()
    send(relay, MAILBOX, ["a@example.com"], msg(MAILBOX, "a@example.com"))
    assert len(relay.graph.messages) == 1
    assert "Subject: Test" in relay.graph.messages[0]
    assert relay.graph.paths[0] == "/v1.0/users/research-noreply@kdg.be/sendMail"
    send(relay, MAILBOX, ["a@example.com"], msg(MAILBOX, "a@example.com"))
    assert relay.graph.tokens == 1  # the token is cached


def test_envelope_only_recipient_becomes_bcc(start_relay: Callable[..., Relay]) -> None:
    relay = start_relay()
    send(relay, MAILBOX, ["a@example.com", "hidden@example.com"], msg(MAILBOX, "a@example.com"))
    assert relay.graph.messages[0].startswith("Bcc: hidden@example.com\r\n")


@pytest.mark.parametrize(
    ("password", "sender", "to", "body", "code"),
    [
        ("wrong-password-xxxxxxx", MAILBOX, ["a@example.com"], msg(MAILBOX, "a@example.com"), 535),
        (PASSWORD, "boss@kdg.be", ["a@example.com"], msg(MAILBOX, "a@example.com"), 550),
        (PASSWORD, MAILBOX, ["a@example.com"], msg("boss@kdg.be", "a@example.com"), 554),
        (PASSWORD, MAILBOX, ["a@example.com"], msg(MAILBOX, "a@example.com, b@example.com"), 554),
    ],
    ids=["wrong password", "other envelope sender", "other From header", "header recipient not in envelope"],
)
def test_refusals(
    start_relay: Callable[..., Relay], password: str, sender: str, to: list[str], body: str, code: int
) -> None:
    relay = start_relay()
    with pytest.raises(smtplib.SMTPException) as e:
        send(relay, sender, to, body, password)
    assert getattr(e.value, "smtp_code", None) == code or str(code) in str(e.value)
    assert relay.graph.messages == []


def test_client_ip_not_allowed(start_relay: Callable[..., Relay]) -> None:
    # Loopback is always allowed (health check), so test the rule on the config itself.
    cfg = replace(load_config(BASE_ENV), allowed_nets=[ipaddress.ip_network("192.168.0.0/24")])
    assert cfg.allowed("192.168.0.118")
    assert cfg.allowed("::ffff:192.168.0.118")
    assert not cfg.allowed("10.0.0.1")
    assert cfg.allowed("127.0.0.1")


def test_connection_refused_before_greeting(
    start_relay: Callable[..., Relay], monkeypatch: pytest.MonkeyPatch
) -> None:
    relay = start_relay()
    monkeypatch.setattr(Config, "allowed", lambda self, ip: False)
    with pytest.raises(smtplib.SMTPConnectError) as e:
        smtplib.SMTP("127.0.0.1", relay.port, timeout=5)
    assert e.value.smtp_code == 554


def test_mail_without_auth_refused(start_relay: Callable[..., Relay]) -> None:
    relay = start_relay()
    with smtplib.SMTP("127.0.0.1", relay.port, timeout=5) as c:
        c.ehlo()
        code, _ = c.mail(MAILBOX)
    assert code == 530


@pytest.mark.parametrize(("status", "code"), [(503, 451), (429, 451), (403, 554)])
def test_graph_errors_map_to_smtp(start_relay: Callable[..., Relay], status: int, code: int) -> None:
    relay = start_relay()
    relay.graph.status = status
    with pytest.raises(smtplib.SMTPDataError) as e:
        send(relay, MAILBOX, ["a@example.com"], msg(MAILBOX, "a@example.com"))
    assert e.value.smtp_code == code


def test_rate_limit(start_relay: Callable[..., Relay]) -> None:
    relay = start_relay(rate_per_minute=1)
    send(relay, MAILBOX, ["a@example.com"], msg(MAILBOX, "a@example.com"))
    with pytest.raises(smtplib.SMTPDataError) as e:
        send(relay, MAILBOX, ["a@example.com"], msg(MAILBOX, "a@example.com"))
    assert e.value.smtp_code == 451


def test_too_many_recipients(start_relay: Callable[..., Relay]) -> None:
    relay = start_relay(max_recipients=1)
    refused = send(relay, MAILBOX, ["a@example.com", "b@example.com"], msg(MAILBOX, "a@example.com"))
    assert refused == {"b@example.com": (452, b"4.5.3 Too many recipients")}
    assert len(relay.graph.messages) == 1


def test_config() -> None:
    base = {k: v for k, v in BASE_ENV.items() if not k.endswith("_URL")}
    assert load_config(base).token_url == "https://login.microsoftonline.com/tenant/oauth2/v2.0/token"
    with pytest.raises(PlaceholderError):
        load_config({**base, "CLIENT_SECRET": "[[OCDI_MAIL_RELAY_CLIENT_SECRET]]"})
    with pytest.raises(ConfigError, match="shorter than 16"):
        load_config({**base, "SMTP_USER_KEYCLOAK": "short"})
    with pytest.raises(ConfigError, match="SMTP_USER_<NAME>"):
        load_config({k: v for k, v in base.items() if k != "SMTP_USER_KEYCLOAK"})
    cfg = load_config({**base, "ALLOWED_NETS": "192.168.0.118, 10.0.0.0/8", "LISTEN": "127.0.0.1:2626"})
    assert cfg.allowed("192.168.0.118")
    assert not cfg.allowed("192.168.0.119")
    assert cfg.allowed("10.1.2.3")
    assert (cfg.host, cfg.port) == ("127.0.0.1", 2626)
    assert json.dumps(cfg.users) == json.dumps({"keycloak": PASSWORD})
