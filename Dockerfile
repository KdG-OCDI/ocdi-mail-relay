# Python on distroless: no shell, no package manager, runs as non-root.
# Build and runtime both use Python 3.13 (Debian 13); the dependencies are pure Python.
FROM ghcr.io/astral-sh/uv:0.9 AS uv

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

FROM gcr.io/distroless/python3-debian13:nonroot
COPY --from=build /app /app
ENV PYTHONPATH=/app PYTHONUNBUFFERED=1 PYTHONDONTWRITEBYTECODE=1
USER nonroot:nonroot
EXPOSE 2525
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s CMD ["python3", "-m", "ocdi_mail_relay", "--healthcheck"]
ENTRYPOINT ["python3", "-m", "ocdi_mail_relay"]
