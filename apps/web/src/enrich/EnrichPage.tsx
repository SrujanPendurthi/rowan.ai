import { useState } from 'react';
import { Link, useParams } from 'react-router';
import { parseCandidates } from './candidates.ts';
import { QuoteRun } from './QuoteRun.tsx';

export function EnrichPage() {
  const {id} = useParams();
  return <EnrichForm key={id} id={id}/>;
}

function EnrichForm({id}: {id: string | undefined}) {
  const [text, setText] = useState('');
  return <>
    <h1>Add candidates</h1>
    <QuoteRun buyBoxId={id} getCandidates={() => parseCandidates(text)}>
      {({busy, resetQuote}) => <>
        <label>Candidates CSV<textarea disabled={busy} value={text} onChange={e => {
          setText(e.target.value);
          resetQuote();
        }}/></label>
        <p>Required columns: legal_name, state. Optional: ref, uei, cage, filing:fl, fein, license:fl.</p>
      </>}
    </QuoteRun>
    <Link to={'/buy-boxes/' + id}>Back to lead list</Link>
  </>;
}
