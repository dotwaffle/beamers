# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183

ARG BASE_IMAGE=alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
FROM ${BASE_IMAGE}

ARG VERSION
ARG SOURCE_DATE_EPOCH
LABEL org.opencontainers.image.title="Beamers" \
	org.opencontainers.image.version="${VERSION}"

RUN mkdir -p /var/lib/beamers && chown 65532:65532 /var/lib/beamers
COPY --from=beamers-binary --chmod=0555 /beamers-linux-amd64 /usr/local/bin/beamers

USER 65532:65532
WORKDIR /var/lib/beamers
VOLUME ["/var/lib/beamers"]
EXPOSE 8443
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/beamers"]
CMD ["help"]
