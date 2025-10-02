# Stage 1: Build the Go application
FROM golang:latest AS builder
WORKDIR /app
COPY . .
ENV CGO_ENABLED=0
RUN go build -o request_forwarder .

# Stage 2: Create the distroless image
FROM alpine:latest
WORKDIR /app
COPY --from=builder /app/request_forwarder .
CMD ["./request_forwarder"]