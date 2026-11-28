# The adf desktop image: Debian with Xvfb, openbox, tint2, xdotool, scrot, Firefox ESR, Chromium, fonts
# and adf-agent, provisioned by the same scripts adf uses when it builds the template locally.
# Build from the repository root, since the agent is built from source:
#   docker buildx build --platform linux/amd64 -f internal/image/Dockerfile .
# CI builds it for linux/amd64 and linux/arm64 and attaches it to a GitHub Release, so adf can
# create the desktop template without installing packages on the user's machine.

# The agent cross-compiles on the build machine instead of under emulation.
FROM --platform=$BUILDPLATFORM golang:1.25 AS agent
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
# All of internal/, so a new import in the guest agent cannot break the image build.
COPY internal internal
COPY cmd/adf-agent cmd/adf-agent
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /adf-agent ./cmd/adf-agent

FROM debian:trixie-slim
COPY internal/image/desktop-setup.sh /tmp/adf-setup.sh
COPY internal/image/desktop-start.sh /usr/local/bin/desktop-start
RUN sh /tmp/adf-setup.sh && rm /tmp/adf-setup.sh && chmod 755 /usr/local/bin/desktop-start
COPY --from=agent /adf-agent /usr/local/bin/adf-agent
ARG ADF_IMAGE_VERSION
RUN test -n "$ADF_IMAGE_VERSION" && echo "$ADF_IMAGE_VERSION" > /etc/adf-image-version
