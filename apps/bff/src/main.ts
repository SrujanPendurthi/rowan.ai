import http from 'node:http';
import pg from 'pg';
import { createApp } from './app.ts';
import { loadConfig } from './config.ts';

const config = loadConfig(process.env);
const pool = new pg.Pool({ connectionString: config.databaseUrl, connectionTimeoutMillis: 2000 });
pool.on('error', (error: Error) => {
  console.error(error);
});
const server = http.createServer(createApp({ pool, config }));
server.listen(config.port);
let stopping = false;
function shutdown() {
  if (stopping) return;
  stopping = true;
  // Give proxied calls their 30s deadline, then bound HTTP and pool shutdown.
  const deadline = setTimeout(() => process.exit(1), 35_000);
  server.close(() => {
    void pool.end().catch((error: unknown) => {
      console.error(error);
      process.exitCode = 1;
    }).finally(() => {
      clearTimeout(deadline);
    });
  });
  server.closeIdleConnections();
}
process.on('SIGTERM', shutdown);
process.on('SIGINT', shutdown);
