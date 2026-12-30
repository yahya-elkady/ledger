FROM golang:1.26-alpine AS builder
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -o /mock .
FROM scratch
COPY --from=builder /mock /mock
ENTRYPOINT ["/mock"]
