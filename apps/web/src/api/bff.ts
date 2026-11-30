import { z } from 'zod';
import { advanceAuthEpoch, api } from './client.ts';
export const MeSchema=z.object({user:z.object({id:z.uuid(),email:z.email()}),workspace:z.object({id:z.uuid(),name:z.string(),tier:z.string()})});
export type Me=z.infer<typeof MeSchema>;
export const ApiKeySchema=z.object({id:z.uuid(),label:z.string(),monthly_spend_cap:z.number().nonnegative(),
  rate_per_minute:z.number().int(),created_at:z.iso.datetime(),revoked_at:z.iso.datetime().nullable()});
export const ApiKeyListSchema=z.object({keys:z.array(ApiKeySchema)});
export const CreatedKeySchema=z.object({key:ApiKeySchema,token:z.string().startsWith('rk_live_')});
export const me=()=>api('/me',MeSchema);
export async function login(email: string, password: string): Promise<Me> {
  const account = await api('/auth/login', MeSchema, {method: 'POST', body: {email, password}});
  advanceAuthEpoch();
  return account;
}
export async function signup(email: string, password: string, workspaceName: string): Promise<Me> {
  const account = await api('/auth/signup', MeSchema, {method: 'POST', body: {email, password, workspace_name: workspaceName}});
  advanceAuthEpoch();
  return account;
}
export async function logout(): Promise<void> {
  await api('/auth/logout', z.undefined(), {method: 'POST'});
  advanceAuthEpoch();
}

export async function mailAvailable(signal: AbortSignal): Promise<boolean> {
  const result = await api('/auth/mail', z.object({ available: z.boolean() }), {
    signal, referrerPolicy: 'no-referrer',
  });
  return result.available;
}

const accountAction = (action: 'forgot' | 'reset' | 'request-verification' | 'verify', body: unknown) =>
  api(`/auth/${action}`, z.object({ ok: z.literal(true) }), { method: 'POST', body, referrerPolicy: 'no-referrer' });

export const requestPasswordReset = (email: string) => accountAction('forgot', { email });
export const resetPassword = (token: string, password: string) => accountAction('reset', { token, password });
export const requestEmailVerification = (email: string) => accountAction('request-verification', { email });
export const verifyEmail = (token: string) => accountAction('verify', { token });
