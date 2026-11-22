import { ApiError } from '../api/client.ts';
export function ErrorPanel({error}:{error:unknown}) {
  if(!error)return null;
  return <p role="alert">{error instanceof ApiError ? error.code==='unexpected_response' ?
    'Unexpected response from the server.' : error.message : 'Something went wrong.'}</p>;
}
