# The alchemica server image: the web app, workers, the LLM proxy and the egress proxy.
# (Jobs run in a different image, deploy/runner.Dockerfile, with no secrets inside.)
#
#   docker build -f deploy/Dockerfile -t alchemica .
#
# Workers start job containers through the host's Docker socket, so this image carries the
# docker CLI. Everything runs as an unprivileged user (uid 10001).

FROM docker:27-cli AS docker-cli

# The web app (web/): built here, so the image never depends on a build made elsewhere.
FROM node:24-slim AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build -- --outDir /web/dist

FROM python:3.12-slim

RUN apt-get update \
 && apt-get install -y --no-install-recommends git ca-certificates \
 && rm -rf /var/lib/apt/lists/*
COPY --from=docker-cli /usr/local/bin/docker /usr/local/bin/docker

# Dependencies first, in their own layer: rebuilt only when pyproject.toml changes, so an
# upgrade that only changes alchemica's code rebuilds in seconds. Downloads are cached too.
COPY pyproject.toml /opt/alchemica/
RUN --mount=type=cache,target=/root/.cache/pip \
    python -c "import tomllib; p = tomllib.load(open('/opt/alchemica/pyproject.toml', 'rb'))['project']; print('\n'.join(p['dependencies'] + p['optional-dependencies'].get('postgres', [])))" > /tmp/requirements.txt \
 && pip install --timeout 120 --retries 10 -r /tmp/requirements.txt && rm /tmp/requirements.txt
COPY README.md /opt/alchemica/
COPY alchemica /opt/alchemica/alchemica
COPY --from=web /web/dist /opt/alchemica/alchemica/static/app
RUN --mount=type=cache,target=/root/.cache/pip pip install --timeout 120 --retries 10 --no-deps /opt/alchemica

RUN useradd --create-home --uid 10001 alchemica && mkdir -p /data/home && chown -R alchemica:alchemica /data
USER alchemica
ENV ALCHEMICA_HOME=/data/home \
    PYTHONUNBUFFERED=1
WORKDIR /data
EXPOSE 21312
CMD ["alchemica", "serve"]
