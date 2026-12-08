"""Configuration from environment variables (see README.md)."""

import ipaddress
from collections.abc import Mapping
from dataclasses import dataclass, field
from pathlib import Path

type Network = ipaddress.IPv4Network | ipaddress.IPv6Network
type Address = ipaddress.IPv4Address | ipaddress.IPv6Address


class ConfigError(ValueError):
    """The configuration is incomplete or wrong."""


class PlaceholderError(ConfigError):
    """A secret still holds an unfilled Komodo variable such as "[[NAME]]"."""


@dataclass(frozen=True)
class Config:
    tenant_id: str
    client_id: str
    client_secret: str
    mailbox: str  # the one mailbox all mail is sent from, lowercase
    users: dict[str, str]  # SMTP username -> password
    allowed_nets: list[Network] = field(default_factory=list)  # empty = any client
    host: str = "0.0.0.0"  # noqa: S104 - the container port is published on a private IP only
    port: int = 2525
    hostname: str = "ocdi-mail-relay"
    max_bytes: int = 3_000_000
    max_recipients: int = 50
    rate_per_minute: int = 60
    token_url: str = ""
    graph_url: str = "https://graph.microsoft.com/v1.0"

    def allowed(self, ip: str) -> bool:
        if not self.allowed_nets:
            return True
        try:
            addr = ipaddress.ip_address(ip)
        except ValueError:
            return False
        if isinstance(addr, ipaddress.IPv6Address) and addr.ipv4_mapped:
            addr = addr.ipv4_mapped
        # Loopback is only reachable from inside the container: the health check uses it.
        return addr.is_loopback or any(addr in net for net in self.allowed_nets)


def _int(env: Mapping[str, str], key: str, default: int, minimum: int = 1) -> int:
    raw = env.get(key, "").strip() or str(default)
    try:
        value = int(raw)
    except ValueError:
        raise ConfigError(f"{key}: not a number") from None
    if value < minimum:
        raise ConfigError(f"{key}: must be at least {minimum}")
    return value


def split_listen(listen: str) -> tuple[str, int]:
    host, sep, port = listen.rpartition(":")
    if not sep or not port.isdigit():
        raise ConfigError("LISTEN: expected host:port or :port")
    return host.strip("[]") or "0.0.0.0", int(port)  # noqa: S104


def load_config(env: Mapping[str, str]) -> Config:
    def get(key: str, default: str = "") -> str:
        return env.get(key, "").strip() or default

    secret = get("CLIENT_SECRET")
    if secret_file := get("CLIENT_SECRET_FILE"):
        try:
            secret = Path(secret_file).read_text().strip()
        except OSError as e:
            raise ConfigError(f"CLIENT_SECRET_FILE: {e.strerror}") from None

    # One SMTP account per client app: SMTP_USER_<NAME>=<password>, username = lowercase <NAME>.
    users = {
        key.removeprefix("SMTP_USER_").lower(): value
        for key, value in env.items()
        if key.startswith("SMTP_USER_") and key != "SMTP_USER_"
    }

    # Placeholders first: a missing Komodo variable must say so, not "missing CLIENT_SECRET".
    if any(s.startswith("[[") for s in [secret, *users.values()]):
        raise PlaceholderError("a secret is not set yet (still a [[VARIABLE]] placeholder)")

    tenant_id, client_id, mailbox = get("TENANT_ID"), get("CLIENT_ID"), get("MAILBOX").lower()
    required = {"TENANT_ID": tenant_id, "CLIENT_ID": client_id, "CLIENT_SECRET": secret, "MAILBOX": mailbox}
    missing = [key for key, value in required.items() if not value]
    if not users:
        missing.append("SMTP_USER_<NAME>")
    if missing:
        raise ConfigError("missing settings: " + ", ".join(missing))
    for user, password in users.items():
        if len(password) < 16:
            raise ConfigError(f"password of SMTP user {user!r} is shorter than 16 characters")

    nets: list[Network] = []
    for item in get("ALLOWED_NETS").split(","):
        if item := item.strip():
            try:
                nets.append(ipaddress.ip_network(item, strict=False))
            except ValueError as e:
                raise ConfigError(f"ALLOWED_NETS: {e}") from None

    host, port = split_listen(get("LISTEN", ":2525"))
    return Config(
        tenant_id=tenant_id,
        client_id=client_id,
        client_secret=secret,
        mailbox=mailbox,
        users=users,
        allowed_nets=nets,
        host=host,
        port=port,
        hostname=get("HOSTNAME_SMTP", "ocdi-mail-relay"),
        max_bytes=_int(env, "MAX_MESSAGE_BYTES", 3_000_000),
        max_recipients=_int(env, "MAX_RECIPIENTS", 50),
        rate_per_minute=_int(env, "RATE_PER_MINUTE", 60),
        token_url=get("TOKEN_URL", f"https://login.microsoftonline.com/{tenant_id}/oauth2/v2.0/token"),
        graph_url=get("GRAPH_URL", "https://graph.microsoft.com/v1.0").rstrip("/"),
    )
