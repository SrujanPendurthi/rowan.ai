import {expect,test,vi} from 'vitest';
import {screen,fireEvent,waitFor} from '@testing-library/react';
import {fakeApi,renderApp,json,sessionRoutes} from './fakeApi.ts';
const id='00000000-0000-4000-8000-000000000010';
const key={id,label:'agent',monthly_spend_cap:500,rate_per_minute:120,created_at:'2026-11-21T00:00:00Z',revoked_at:null};
test('list statuses, create token warning and copy, leaving clears token',async()=>{
 const copy=vi.fn().mockResolvedValue(undefined);
 Object.defineProperty(navigator,'clipboard',{value:{writeText:copy},configurable:true});
 fakeApi({...sessionRoutes,'GET /api/keys':()=>json({keys:[key,{...key,id:id.replace('010','011'),label:'old',revoked_at:key.created_at}]}),
 'POST /api/keys':()=>json({key:{...key,label:'new'},token:'rk_live_secret'})});
 renderApp('/settings/keys');await screen.findByText('Active');expect(screen.getByText('Revoked')).toBeVisible();
 fireEvent.change(screen.getByLabelText('Label'),{target:{value:'new'}});
 fireEvent.click(screen.getByRole('button',{name:'Create key'}));
 await screen.findByText('This key is shown once. Store it now.');
 expect(screen.getByLabelText('New API key')).toHaveValue('rk_live_secret');
 fireEvent.click(screen.getByRole('button',{name:'Copy'}));
 expect(copy).toHaveBeenCalledWith('rk_live_secret');
 fireEvent.click(screen.getByRole('link',{name:'Buy-Boxes'}));
 await screen.findByRole('heading',{name:'Buy-Boxes'});
 expect(screen.queryByLabelText('New API key')).not.toBeInTheDocument();
});
test('cap above 1000000 blocked client side',async()=>{
 const calls=fakeApi({...sessionRoutes,'GET /api/keys':()=>json({keys:[]})});
 renderApp('/settings/keys');await screen.findByLabelText('Label');
 fireEvent.change(screen.getByLabelText('Label'),{target:{value:'new'}});
 fireEvent.change(screen.getByLabelText('Monthly spend cap'),{target:{value:'1000001'}});
 fireEvent.submit(screen.getByRole('button',{name:'Create key'}).closest('form')!);
 expect(calls.some(c=>c.method==='POST')).toBe(false);
});
test.each([true,false])('revoke confirmation %s',async confirmed=>{
 vi.spyOn(window,'confirm').mockReturnValue(confirmed);
 const calls=fakeApi({...sessionRoutes,'GET /api/keys':()=>json({keys:[key]}),
 ['DELETE /api/keys/'+id]:()=>new Response(null,{status:204})});
 renderApp('/settings/keys');await screen.findByText('agent');
 fireEvent.click(screen.getByRole('button',{name:'Revoke'}));
 if(confirmed)await screen.findByText('Revoked');
 await waitFor(()=>expect(calls.filter(c=>c.method==='DELETE')).toHaveLength(confirmed?1:0));
});

test.each(['missing','rejected'])('clipboard %s shows manual copy help',async mode=>{
 Object.defineProperty(navigator,'clipboard',{value:mode==='missing'?undefined:{writeText:vi.fn().mockRejectedValue(new Error('denied'))},configurable:true});
 fakeApi({...sessionRoutes,'GET /api/keys':()=>json({keys:[]}),
 'POST /api/keys':()=>json({key,token:'rk_live_secret'})});
 renderApp('/settings/keys');await screen.findByLabelText('Label');
 fireEvent.change(screen.getByLabelText('Label'),{target:{value:'new'}});
 fireEvent.click(screen.getByRole('button',{name:'Create key'}));await screen.findByLabelText('New API key');
 fireEvent.click(screen.getByRole('button',{name:'Copy'}));
 await screen.findByText('Copy failed — select the key and copy it manually.');
});
