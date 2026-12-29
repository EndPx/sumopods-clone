FROM golang:1.26-alpine AS build
WORKDIR /src
COPY main.go index.html ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /field-notes main.go
FROM scratch
COPY --from=build /field-notes /field-notes
USER 65532:65532
ENTRYPOINT ["/field-notes"]
