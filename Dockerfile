# Two stages, like the OCDI template repos:
#   dev   uv + source mounted by compose.yaml, for local development
#   prod  distroless Python: no shell, no package manager, non-root (what GitHub builds and Komodo runs)
# Build and runtime both use Python 3.13 (Debian 13); the dependencies are pure Python.
FROM ghcr.io/astral-sh/uv:0.13 AS uv

FROM python:3.13-slim-trixie AS dev
COPY --from=uv /uv /usr/local/bin/uv
WORKDIR /src
ENV UV_COMPILE_BYTECODE=1 UV_LINK_MODE=copy UV_PYTHON_DOWNLOADS=never UV_PROJECT_ENVIRONMENT=/venv
COPY pyproject.toml uv.lock README.md ./
RUN uv sync --locked --no-install-project
COPY src ./src
RUN uv sync --locked
CMD ["uv", "run", "--no-sync", "python", "-m", "ocdi_mail_relay"]

FROM python:3.13-slim-trixie AS build
COPY --from=uv /uv /usr/local/bin/uv
WORKDIR /src
ENV UV_COMPILE_BYTECODE=1 UV_LINK_MODE=copy UV_PYTHON_DOWNLOADS=never
COPY pyproject.toml uv.lock README.md ./
# Dependencies are installed only if their hashes match uv.lock.
RUN uv export --frozen --no-dev --no-emit-project -o requirements.txt \
 && uv pip install --require-hashes --no-deps --target /app -r requirements.txt
COPY src ./src
RUN uv pip install --no-deps --target /app .

FROM gcr.io/distroless/python3-debian13:nonroot AS prod
COPY --from=build /app /app
ENV PYTHONPATH=/app PYTHONUNBUFFERED=1 PYTHONDONTWRITEBYTECODE=1
USER nonroot:nonroot
EXPOSE 2525
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s CMD ["python3", "-m", "ocdi_mail_relay", "--healthcheck"]
ENTRYPOINT ["python3", "-m", "ocdi_mail_relay"]
