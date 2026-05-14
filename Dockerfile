# syntax=docker/dockerfile:1
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY main.go ./
RUN go mod init stitcher 2>/dev/null || true
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /out/stitcher main.go

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/stitcher /stitcher
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/stitcher"]
CMD ["-listen", ":8080", "-v"]
