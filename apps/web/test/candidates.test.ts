import {expect,test} from 'vitest';
import {parseCandidates} from '../src/enrich/candidates.ts';
test('CSV parses quoted commas and maps identifiers',()=>{
 expect(parseCandidates('legal_name,state,uei\n"Acme, LLC",fl,123\nOther,ga,456')).toEqual({errors:[],candidates:[
 {ref:'row-2',legal_name:'Acme, LLC',state:'FL',ids:{uei:'123'}},{ref:'row-3',legal_name:'Other',state:'GA',ids:{uei:'456'}}]});
});
test('missing state column rejected',()=>expect(parseCandidates('legal_name\nAcme').errors.length).toBeGreaterThan(0));
test('blank name reports row 2',()=>expect(parseCandidates('legal_name,state\n,FL').errors[0]).toMatch(/^row 2:/));
test('501 rows rejected',()=>expect(parseCandidates('legal_name,state\n'+Array.from({length:501},()=> 'Acme,FL').join('\n')).errors.length).toBeGreaterThan(0));
