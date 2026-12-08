"""Entry point: `python -m ocdi_mail_relay` runs the relay, `--healthcheck` checks the SMTP greeting."""

import argparse
import asyncio
import json
import logging
import os
import signal
import socket
import sys
from importlib.metadata import version

from .config import ConfigError, PlaceholderError, load_config, split_listen
from .graph import GraphClient
from .relay import Handler, RelaySMTP

log = logging.getLogger("ocdi_mail_relay")
_STANDARD = set(vars(logging.makeLogRecord({})))


class JsonFormatter(logging.Formatter):
    def format(self, record: logging.LogRecord) -> str:
        out = {"time": self.formatTime(record), "level": record.levelname, "msg": record.getMessage()}
        out.update({k: v for k, v in vars(record).items() if k not in _STANDARD and k != "message"})
        return json.dumps(out, default=str)


def setup_logging() -> None:
    handler = logging.StreamHandler(sys.stdout)
    handler.setFormatter(JsonFormatter())
    logging.basicConfig(level=logging.INFO, handlers=[handler])
    # aiosmtpd logs every command, and warns on each login about its own deprecated login_data.
    logging.getLogger("mail.log").setLevel(logging.ERROR)
    logging.getLogger("httpx").setLevel(logging.WARNING)


async def wait_for_signal() -> None:
    stop = asyncio.Event()
    loop = asyncio.get_running_loop()
    for sig in (signal.SIGINT, signal.SIGTERM):
        loop.add_signal_handler(sig, stop.set)
    await stop.wait()


async def serve() -> int:
    try:
        cfg = load_config(os.environ)
    except PlaceholderError as e:
        # Komodo leaves an unknown [[VARIABLE]] as literal text: wait instead of restarting in a loop.
        log.error("waiting: set the Komodo secret variables, then redeploy", extra={"error": str(e)})
        await wait_for_signal()
        return 0
    except ConfigError as e:
        log.error("bad configuration", extra={"error": str(e)})
        return 2

    graph = GraphClient(cfg)
    handler = Handler(cfg, graph)
    loop = asyncio.get_running_loop()
    server = await loop.create_server(lambda: RelaySMTP(handler), cfg.host, cfg.port)
    log.info(
        "listening",
        extra={
            "addr": f"{cfg.host}:{cfg.port}",
            "mailbox": cfg.mailbox,
            "users": len(cfg.users),
            "allowed_nets": len(cfg.allowed_nets),
            "version": version("ocdi-mail-relay"),
        },
    )
    await wait_for_signal()
    log.info("stopping")
    server.close()
    await server.wait_closed()
    await graph.aclose()
    return 0


def healthcheck() -> int:
    """Connect to the local SMTP port and expect a greeting.

    220, or 554 when ALLOWED_NETS leaves out loopback: either way the relay answers. Loopback gets no
    exception in the allowlist, so a container on the host network cannot be used by local processes.
    """
    try:
        _, port = split_listen(os.environ.get("LISTEN", "").strip() or ":2525")
        with socket.create_connection(("127.0.0.1", port), timeout=3) as conn:
            line = conn.makefile("rb").readline().decode(errors="replace")
            conn.sendall(b"QUIT\r\n")
    except (OSError, ConfigError) as e:
        print(e, file=sys.stderr)
        return 1
    if not line.startswith(("220 ", "554 5.7.1")):
        print("no 220 greeting:", line.strip(), file=sys.stderr)
        return 1
    return 0


def main() -> None:
    parser = argparse.ArgumentParser(prog="ocdi-mail-relay")
    parser.add_argument(
        "--healthcheck", action="store_true", help="check that the SMTP port answers, then exit"
    )
    args = parser.parse_args()
    if args.healthcheck:
        sys.exit(healthcheck())
    setup_logging()
    sys.exit(asyncio.run(serve()))


if __name__ == "__main__":
    main()
