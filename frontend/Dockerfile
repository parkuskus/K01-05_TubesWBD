# syntax=docker/dockerfile:1

FROM node:24-alpine AS deps
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci

FROM node:24-alpine AS builder
WORKDIR /app
ARG GO_API_ORIGIN=http://127.0.0.1:8080
ENV GO_API_ORIGIN=${GO_API_ORIGIN} \
    NEXT_TELEMETRY_DISABLED=1
COPY --from=deps /app/node_modules ./node_modules
COPY . .
RUN npm run build

FROM node:24-alpine AS runner
WORKDIR /app
ARG GO_API_ORIGIN=http://127.0.0.1:8080
ENV NODE_ENV=production \
    NEXT_TELEMETRY_DISABLED=1 \
    GO_API_ORIGIN=${GO_API_ORIGIN} \
    HOSTNAME=0.0.0.0 \
    PORT=3000

COPY --from=builder /app/package.json /app/package-lock.json /app/next.config.ts ./
COPY --from=builder /app/node_modules ./node_modules
COPY --from=builder /app/.next ./.next

USER node
EXPOSE 3000
CMD ["node", "node_modules/next/dist/bin/next", "start", "-H", "0.0.0.0", "-p", "3000"]
