import { expect,test } from 'vitest';
import { toCriteria, emptyCriteria } from '../src/buybox/criteria.ts';
test('states trim uppercase and reject full names',()=>{
 expect(toCriteria({...emptyCriteria,states_in:'fl, ga'})).toEqual({criteria:{states_in:['FL','GA']}});
 expect(toCriteria({...emptyCriteria,states_in:'Florida'})).toHaveProperty('errors.states_in');
});
test('NAICS supports two to six digits only',()=>{
 expect(toCriteria({...emptyCriteria,naics_in:'23822, 2382'})).toEqual({criteria:{naics_in:['23822','2382']}});
 expect(toCriteria({...emptyCriteria,naics_in:'23A'})).toHaveProperty('errors.naics_in');
});
test('dollars convert to cents, ranges validate, empty fields omitted',()=>{
 expect(toCriteria({...emptyCriteria,revenue_min_cents:'$1,500,000.50'})).toEqual({criteria:{revenue_min_cents:150000050}});
 expect(toCriteria({...emptyCriteria,revenue_min_cents:'2',revenue_max_cents:'1'})).toHaveProperty('errors.revenue_min_cents');
 expect(toCriteria(emptyCriteria)).toEqual({criteria:{}});
});
