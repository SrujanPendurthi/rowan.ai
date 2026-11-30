FROM node:24.14.0-bookworm-slim@sha256:d8e448a56fc63242f70026718378bd4b00f8c82e78d20eefb199224a4d8e33d8 AS base

FROM base AS build
WORKDIR /app/apps/bff
COPY apps/bff/package.json apps/bff/package-lock.json ./
RUN npm ci
WORKDIR /app/apps/web
COPY apps/web/package.json apps/web/package-lock.json ./
RUN npm ci
COPY apps/bff/src ../bff/src
COPY apps/web/index.html apps/web/tsconfig.json apps/web/vite.config.ts ./
COPY apps/web/src ./src
COPY apps/web/test ./test
RUN npm run build

FROM base
WORKDIR /app
ENV NODE_ENV=production ROWAN_WEB_DIST=/app/dist
COPY apps/bff/package.json apps/bff/package-lock.json ./
RUN npm ci --omit=dev
COPY apps/bff/src ./src
COPY --from=build /app/apps/web/dist ./dist
USER node
EXPOSE 8081
CMD ["node", "src/main.ts"]
