# syntax=docker/dockerfile:1
# The Segno image: the server on Debian 13 with Debian's own ffmpeg, ImageMagick 7 and rsgain (ADR-10).
# Build from the repository root: docker build -f packaging/docker/Dockerfile --build-arg VERSION=<version> -t segno .
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
	go build -trimpath -ldflags "-s -w -X main.Version=$VERSION" -o /out/segno ./cmd/segno
# The package's config with the image's paths.
RUN sed -e 's#/srv/segno/music#/music/library#g' -e 's#/srv/segno/inbox#/music/inbox#g' \
	-e 's#/opt/segno#/data#g' packaging/deb/segno.toml > /out/segno.toml

FROM debian:trixie-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates ffmpeg imagemagick rsgain tzdata \
 && rm -rf /var/lib/apt/lists/* \
 && install -d -o 1000 -g 1000 /data /music
COPY --from=build /out/segno /usr/bin/segno
COPY --from=build /out/segno.toml /etc/segno/segno.toml
# Any other user works too (--user), if it can write /data and /music.
USER 1000:1000
EXPOSE 7440
ENTRYPOINT ["segno"]
CMD ["serve"]
