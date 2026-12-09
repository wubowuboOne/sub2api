FROM node:24-alpine

ENV NODE_ENV=production HOST=0.0.0.0 PORT=14326
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci --omit=dev --ignore-scripts --no-audit --no-fund
COPY LICENSE server.mjs ./
COPY lib ./lib
USER node
EXPOSE 14326
CMD ["node", "server.mjs"]
