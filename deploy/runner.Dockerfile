# The job container: where the agent, setup/test commands and custom steps run.
# It holds no secrets. alchemica starts it with no capabilities, a read-only root, resource
# limits, on an internal network that only reaches the LLM proxy and the egress proxy.
#
#   docker build -f deploy/runner.Dockerfile -t alchemica-runner .
#
# Add the toolchains your repos need (Go, Java, Rust, …) in a Dockerfile FROM this image and
# point [sandbox] image at it.

FROM python:3.12-slim

RUN apt-get update \
 && apt-get install -y --no-install-recommends git procps ca-certificates nodejs npm \
 && rm -rf /var/lib/apt/lists/* \
 && pip install --no-cache-dir --timeout 120 --retries 10 uv

# Dependencies first, in their own layer: rebuilt only when pyproject.toml changes, so an
# upgrade that only changes alchemica's code rebuilds in seconds. Downloads are cached too.
COPY pyproject.toml /opt/alchemica/
RUN --mount=type=cache,target=/root/.cache/pip \
    python -c "import tomllib; p = tomllib.load(open('/opt/alchemica/pyproject.toml', 'rb'))['project']; print('\n'.join(p['dependencies'] + p['optional-dependencies'].get('none', [])))" > /tmp/requirements.txt \
 && pip install --timeout 120 --retries 10 -r /tmp/requirements.txt && rm /tmp/requirements.txt
COPY README.md /opt/alchemica/
COPY alchemica /opt/alchemica/alchemica
RUN --mount=type=cache,target=/root/.cache/pip pip install --timeout 120 --retries 10 --no-deps /opt/alchemica

# alchemica runs the container as the worker's uid; this user is the fallback.
RUN useradd --create-home --uid 10001 runner
USER runner
ENV HOME=/home/runner
WORKDIR /work
CMD ["sleep", "infinity"]
