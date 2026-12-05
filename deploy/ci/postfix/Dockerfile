# Test-stack postfix: Debian's package, with main.cf and master.cf mounted at run time. The
# init service runs on this image too, which is why openssl is here.
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

# The postfix postinst writes a throwaway main.cf from debconf answers; the mounted one wins.
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      postfix ca-certificates openssl \
 && apt-get clean

# `postfix check` creates the queue subdirectories in a fresh volume and repairs owners and
# modes. exec so postfix is PID 1 and receives SIGTERM for a graceful stop.
ENTRYPOINT ["sh", "-c", "postfix check && exec postfix start-fg"]
