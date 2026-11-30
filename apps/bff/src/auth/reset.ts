import { randomBytes } from 'node:crypto';
import type { IncomingMessage, ServerResponse } from 'node:http';
import { setImmediate as defer } from 'node:timers/promises';
import { z } from 'zod';
import type { Deps } from '../app.ts';
import { BadRequestError, PayloadTooLargeError, parseJSON, readBody, sendError, sendJSON } from '../http.ts';
import { createMailer, type Mailer } from '../mail.ts';
import { email, password } from './credentials.ts';
import { AccountLimiter } from './limiter.ts';
import { hashPassword } from './password.ts';
import { hashToken } from './tokens.ts';

const requestBody = z.object({ email });
const verifyBody = z.object({ token: z.string().regex(/^[A-Za-z0-9_-]{43}$/) });
const resetBody = verifyBody.extend({ password });
const lifetime = { reset: 30 * 60_000, verify: 24 * 60 * 60_000 };
const maxPendingMail = 64;
const issueTimeoutMs = 2_000;
const defaultSendTimeoutMs = 10_000;
type Purpose = keyof typeof lifetime;

function rateLimited(res: ServerResponse, wait: number): boolean {
  if (!wait) return false;
  sendError(res, 429, 'rate_limited', 'too many attempts', { 'Retry-After': String(wait) });
  return true;
}

export function accountRoutes(deps: Deps) {
  const mailer = deps.config.mail.mode === 'off' ? undefined : deps.mailer ?? createMailer(deps.config);
  const now = deps.now ?? (() => new Date());
  const hash = deps.hashPassword ?? hashPassword;
  const sendTimeoutMs = deps.mailTimeoutMs ?? defaultSendTimeoutMs;
  const resetEmails = new AccountLimiter(5);
  let hashing = false;
  let pendingMail = 0;

  async function sendLink(sender: Mailer, address: string, purpose: Purpose): Promise<void> {
    pendingMail++;
    try {
      await defer();
      const token = randomBytes(32).toString('base64url');
      // The upsert replaces the previous token for this purpose.
      const query = {
        text: `WITH issued AS (
           INSERT INTO account_tokens (user_id, purpose, token_hash, expires_at)
           SELECT id, $2::text, $3::bytea, $4::timestamptz FROM users WHERE lower(email) = $1
           ON CONFLICT (user_id, purpose) DO UPDATE
           SET token_hash = EXCLUDED.token_hash, expires_at = EXCLUDED.expires_at
           RETURNING user_id
         )
         SELECT u.email FROM issued JOIN users AS u ON u.id = issued.user_id`,
        values: [address, purpose, hashToken(token), new Date(now().getTime() + lifetime[purpose])],
        query_timeout: issueTimeoutMs,
      };
      const { rows: [recipient] } = await deps.pool.query<{ email: string }>(query);
      if (!recipient) return;
      const link = `${deps.config.webOrigin}/${purpose}#token=${token}`;
      const message = purpose === 'reset'
        ? { subject: 'Reset your Rowan password', text: `Reset your Rowan password using this link within 30 minutes:\n\n${link}` }
        : { subject: 'Verify your Rowan email', text: `Verify your Rowan email using this link within 24 hours:\n\n${link}` };
      let timer: ReturnType<typeof setTimeout> | undefined;
      try {
        const deadline = new Promise<never>((_resolve, reject) => {
          timer = setTimeout(() => reject(new Error('account email delivery timed out')), sendTimeoutMs);
        });
        await Promise.race([deadline, sender.send({ to: recipient.email, ...message })]);
      } catch {
        console.error('account email delivery failed');
      } finally {
        clearTimeout(timer);
      }
    } catch {
      console.error('account token issuance failed');
    } finally {
      pendingMail--;
    }
  }

  async function redeem(purpose: Purpose, token: string, newPassword?: string): Promise<'ok' | 'invalid' | number> {
    const tokenHash = hashToken(token);
    let userId: string | undefined;
    let passwordHash: string | undefined;
    if (newPassword !== undefined) {
      // Look the token up first, so bogus tokens never take the hash slot.
      const candidate = (await deps.pool.query<{ user_id: string; email: string }>(
        `SELECT t.user_id, lower(u.email) AS email
         FROM account_tokens AS t JOIN users AS u ON u.id = t.user_id
         WHERE t.token_hash = $1 AND t.purpose = $2 AND t.expires_at > $3`,
        [tokenHash, purpose, now()],
      )).rows[0];
      if (!candidate) return 'invalid';
      // Check and set with no await between them. A busy attempt is not charged and keeps its token.
      if (hashing) return 1;
      hashing = true;
      try {
        const wait = resetEmails.take(candidate.email, now());
        if (wait) return wait;
        userId = candidate.user_id;
        passwordHash = await hash(newPassword);
      } finally {
        hashing = false;
      }
    }

    const db = await deps.pool.connect();
    let committed = false;
    try {
      await db.query('BEGIN');
      const used = (await db.query<{ user_id: string; expires_at: Date }>(
        `DELETE FROM account_tokens
         WHERE token_hash = $1 AND purpose = $2 AND expires_at > $3
           AND ($4::uuid IS NULL OR user_id = $4)
         RETURNING user_id, expires_at`,
        [tokenHash, purpose, now(), userId ?? null],
      )).rows[0];
      const timestamp = now();
      // A concurrent transaction may have held the token row until after expiry.
      if (!used || used.expires_at <= timestamp) return 'invalid';

      if (passwordHash !== undefined) {
        await db.query(
          'UPDATE users SET password_hash = $2, email_verified_at = COALESCE(email_verified_at, $3) WHERE id = $1',
          [used.user_id, passwordHash, timestamp],
        );
        await db.query(
          "UPDATE api_keys SET revoked_at = $2 WHERE user_id = $1 AND kind = 'session' AND revoked_at IS NULL",
          [used.user_id, now()],
        );
      } else {
        await db.query(
          'UPDATE users SET email_verified_at = COALESCE(email_verified_at, $2) WHERE id = $1',
          [used.user_id, timestamp],
        );
      }
      await db.query('COMMIT');
      committed = true;
      return 'ok';
    } finally {
      try {
        if (!committed) await db.query('ROLLBACK');
      } finally {
        db.release();
      }
    }
  }

  function post(path: 'forgot' | 'reset' | 'request-verification' | 'verify',
    run: (req: IncomingMessage, res: ServerResponse, sender: Mailer) => Promise<void>) {
    return {
      method: 'POST', pattern: new RegExp(`^/api/auth/${path}$`), noReferrer: true,
      async handler(req: IncomingMessage, res: ServerResponse): Promise<void> {
        if (!mailer) {
          sendError(res, 503, 'mail_unavailable', 'email is unavailable');
          return;
        }
        try {
          await run(req, res, mailer);
        } catch (error: unknown) {
          if (error instanceof BadRequestError || error instanceof PayloadTooLargeError) throw error;
          // Database errors can contain request data. Only log a fixed message.
          throw new Error('account token operation failed');
        }
      },
    };
  }

  function requestLink(path: 'forgot' | 'request-verification', purpose: Purpose) {
    const ips = new AccountLimiter(100);
    const emails = new AccountLimiter(5);
    return post(path, async (req, res, sender) => {
      // A proxy shares one socket address across callers. Configure a trusted proxy before enabling production mail.
      if (rateLimited(res, ips.take(req.socket.remoteAddress ?? '', now()))) return;
      const body = parseJSON(await readBody(req), requestBody);
      if (rateLimited(res, emails.take(body.email, now()))) return;
      if (rateLimited(res, pendingMail >= maxPendingMail ? 1 : 0)) return;
      void sendLink(sender, body.email, purpose);
      sendJSON(res, 202, { ok: true });
    });
  }

  function consumeLink(purpose: Purpose) {
    return post(purpose, async (req, res) => {
      const body = parseJSON<{ token: string; password?: string }>(
        await readBody(req), purpose === 'reset' ? resetBody : verifyBody,
      );
      const result = await redeem(purpose, body.token, body.password);
      if (result === 'invalid') sendError(res, 400, 'invalid_token', 'This link is invalid or expired.');
      else if (result === 'ok') sendJSON(res, 200, { ok: true });
      else rateLimited(res, result);
    });
  }

  return [
    {
      method: 'GET', pattern: /^\/api\/auth\/mail$/, noReferrer: true,
      handler(_req: IncomingMessage, res: ServerResponse): void {
        sendJSON(res, 200, { available: Boolean(mailer) });
      },
    },
    requestLink('forgot', 'reset'),
    requestLink('request-verification', 'verify'),
    consumeLink('reset'),
    consumeLink('verify'),
  ];
}
