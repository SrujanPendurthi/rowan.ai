export type Candidate={ref:string;legal_name:string;state:string;ids?:Record<string,string>};
export function parseCandidates(text:string):{candidates:Candidate[];errors:string[]} {
  const rows:{line:number;cells:string[]}[]=[];let cells:string[]=[];let field='';let quoted=false;let line=1;let start=1;
  const errors:string[]=[];
  for(let i=0;i<=text.length;i++){
    const char=text[i];
    if(char==='"') {
      if(quoted&&text[i+1]==='"'){field+='"';i++;}else quoted=!quoted;
    } else if((char===','||char==='\n'||char===undefined)&&!quoted) {
      cells.push(field.trim());field='';
      if(char!==','){if(cells.some(c=>c!==''))rows.push({line:start,cells});cells=[];start=line+1;}
    } else if(char!==undefined&&char!=='\r')field+=char;
    if(char==='\n')line++;
  }
  if(quoted)errors.push('row '+start+': unclosed quoted field');
  const header=rows.shift()?.cells??[];
  if(!header.includes('legal_name')||!header.includes('state'))return {candidates:[],errors:['Required columns: legal_name, state']};
  if(rows.length>500)errors.push('At most 500 candidates.');
  const candidates:Candidate[]=[];
  for(const row of rows.slice(0,500)){
    const get=(name:string)=>row.cells[header.indexOf(name)]??'';
    if(!get('legal_name')){errors.push('row '+row.line+': legal_name is required');continue;}
    if(!/^[a-z]{2}$/i.test(get('state'))){errors.push('row '+row.line+': state must be two letters');continue;}
    if(row.cells.length!==header.length){errors.push('row '+row.line+': column count does not match header');continue;}
    const ids:Record<string,string>={};
    for(const key of ['uei','cage','filing:fl','fein','license:fl'])if(get(key))ids[key]=get(key);
    candidates.push({ref:get('ref')||'row-'+row.line,legal_name:get('legal_name'),state:get('state').toUpperCase(),
      ...(Object.keys(ids).length?{ids}:{})});
  }
  return {candidates,errors};
}
