import path from 'node:path';
import { statSync } from 'node:fs';
import { z } from 'zod';

export type Config = {
  webDist?: string;
  databaseUrl: string;
  coreUrl: string;
  webOrigin: string;
  port: number;
  cookieSecure: boolean;
  billingEnabled: boolean;
  mail: { mode: 'off' } | { mode: 'file'; directory: string };
};

const httpURL = z.url({ protocol: /^https?$/ }).transform((value) => value.replace(/\/+$/, ''));
const envSchema = z.object({
  ROWAN_WEB_DIST: z.string().refine(path.isAbsolute, 'must be an absolute path').optional(),
  DATABASE_URL: z.url({ protocol: /^postgres(ql)?$/ }),
  ROWAN_CORE_URL: httpURL,
  ROWAN_WEB_ORIGIN: httpURL.refine((value) => new URL(value).origin === value, 'must be a canonical origin'),
  PORT: z.string().regex(/^\d+$/).transform(Number).pipe(z.number().int().min(1).max(65535)).default(8081),
  ROWAN_COOKIE_SECURE: z.enum(['true', 'false']).default('true').transform((value) => value === 'true'),
  ROWAN_MAIL: z.enum(['off', 'file']).default('off'),
  ROWAN_MAIL_DIR: z.string().refine(path.isAbsolute, 'must be an absolute path').optional(),
});

export function loadConfig(env: NodeJS.ProcessEnv): Config {
  const result = envSchema.safeParse(env);
  if (!result.success) {
    const issue = result.error.issues[0];
    throw new Error(`Invalid ${issue?.path.join('.')}: ${issue?.message}`);
  }
  const { ROWAN_MAIL, ROWAN_MAIL_DIR, ROWAN_COOKIE_SECURE } = result.data;
  let mail: Config['mail'] = { mode: 'off' };
  if (ROWAN_MAIL === 'file') {
    if (ROWAN_COOKIE_SECURE) throw new Error('ROWAN_MAIL=file requires ROWAN_COOKIE_SECURE=false');
    if (!ROWAN_MAIL_DIR) throw new Error('Invalid ROWAN_MAIL_DIR: file mail requires a directory');
    mail = { mode: 'file', directory: ROWAN_MAIL_DIR };
  }
  const dist = result.data.ROWAN_WEB_DIST;
  if (dist !== undefined) {
    try {
      if (!statSync(dist).isDirectory() || !statSync(path.join(dist, 'index.html')).isFile()) throw new Error('invalid dist');
    } catch {
      throw new Error('Invalid ROWAN_WEB_DIST: must be an absolute path to a directory containing index.html');
    }
  }
  return {
    webDist: result.data.ROWAN_WEB_DIST,
    databaseUrl: result.data.DATABASE_URL,
    coreUrl: result.data.ROWAN_CORE_URL,
    webOrigin: result.data.ROWAN_WEB_ORIGIN,
    port: result.data.PORT,
    cookieSecure: result.data.ROWAN_COOKIE_SECURE,
    billingEnabled: env.ROWAN_BILLING === 'test',
    mail,
  };
}
