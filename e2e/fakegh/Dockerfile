# Image for the e2e fake GitHub. The binary is cross-compiled on the host by
# e2e/scripts/setup.sh; this only adds git (http-backend, archive) and the
# fixture repository. Build context: e2e/.
# e2e/scripts/setup.sh passes the ALPINE_VERSION of the main Dockerfile.
ARG ALPINE_VERSION=3.24
FROM alpine:${ALPINE_VERSION}
RUN apk add --no-cache git git-daemon
COPY .build/fakegh /usr/local/bin/fakegh
COPY fixtures/repo /fixtures
USER 65534:65534
ENTRYPOINT ["/usr/local/bin/fakegh"]
