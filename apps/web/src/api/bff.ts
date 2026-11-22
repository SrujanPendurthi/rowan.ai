import { z } from 'zod';
import { api } from './client.ts';
export const MeSchema=z.object({user:z.object({id:z.uuid(),email:z.email()}),workspace:z.object({id:z.uuid(),name:z.string(),tier:z.string()})});
export type Me=z.infer<typeof MeSchema>;
export const ApiKeySchema=z.object({id:z.uuid(),label:z.string(),monthly_spend_cap:z.number().nonnegative(),
  rate_per_minute:z.number().int(),created_at:z.iso.datetime(),revoked_at:z.iso.datetime().nullable()});
export const ApiKeyListSchema=z.object({keys:z.array(ApiKeySchema)});
export const CreatedKeySchema=z.object({key:ApiKeySchema,token:z.string().startsWith('rk_live_')});
export const me=()=>api('/me',MeSchema);
export const login=(email:string,password:string)=>api('/auth/login',MeSchema,{method:'POST',body:{email,password}});
export const signup=(email:string,password:string,workspaceName:string)=>api('/auth/signup',MeSchema,{method:'POST',body:{email,password,workspace_name:workspaceName}});
export const logout=()=>api('/auth/logout',z.undefined(),{method:'POST'});
