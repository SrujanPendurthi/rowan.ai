import { randomUUID } from 'node:crypto';
import { mkdir, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import type { Config } from './config.ts';

export type Mailer = { send(message: { to: string; subject: string; text: string }): Promise<void> };

export function createMailer(config: Config): Mailer | undefined {
  if (config.mail.mode === 'off') return undefined;
  if (config.cookieSecure) throw new Error('ROWAN_MAIL=file requires ROWAN_COOKIE_SECURE=false');
  const { directory } = config.mail;
  return {
    async send({ to, subject, text }) {
      await mkdir(directory, { recursive: true, mode: 0o700 });
      await writeFile(join(directory, `${randomUUID()}.txt`), `To: ${to}\nSubject: ${subject}\n\n${text}\n`, {
        flag: 'wx', mode: 0o600,
      });
    },
  };
}
