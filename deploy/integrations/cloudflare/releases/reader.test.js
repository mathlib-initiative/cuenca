import test from 'node:test';
import assert from 'node:assert/strict';
import reader from './reader.js';
const prefix = 'releases/cuenca/';
function fixture() {
  const calls = [];
  const object = {size: 3, body: 'abc', httpEtag: '"abc"', writeHttpMetadata(h) { h.set('content-type','application/octet-stream'); }};
  return { calls, env: { RELEASE_PREFIX: prefix, RELEASES: {
    async get(k) { calls.push(['get',k]); return object; },
    async head(k) { calls.push(['head',k]); return object; }
  }}};
}
test('only release objects can be read', async () => {
  for(const path of ['/private/secret','/releases/cuenca','/releases/cuenca/../secret','/releases/cuenca/%2e%2e/secret','/releases/cuenca/a%2fb','/releases/cuenca//secret']) {
    const {env,calls}=fixture();
    assert.equal((await reader.fetch(new Request('https://example.org'+path),env)).status,404);
    assert.equal(calls.length,0);
  }
});
test('GET streams an immutable artifact and HEAD omits the body', async () => {
  for(const method of ['GET','HEAD']) {
    const {env,calls}=fixture();const r=await reader.fetch(new Request('https://example.org/'+prefix+'v1/tools.tar.gz',{method}),env);
    assert.equal(r.status,200); assert.equal(await r.text(),method==='GET'?'abc':'');
    assert.equal(r.headers.get('content-length'),'3'); assert.match(r.headers.get('cache-control'),/immutable/);
    assert.deepEqual(calls,[[method.toLowerCase(),prefix+'v1/tools.tar.gz']]);
  }
});
test('writes and missing configuration never access the bucket', async () => {
  const {env,calls}=fixture();assert.equal((await reader.fetch(new Request('https://example.org/'+prefix+'v1',{method:'PUT'}),env)).status,405);
  delete env.RELEASE_PREFIX;assert.equal((await reader.fetch(new Request('https://example.org/'+prefix+'v1'),env)).status,503);assert.equal(calls.length,0);
});

test('native cache paths never reach the private release bucket', async () => {
  const {env,calls}=fixture();
  for (const method of ['GET','HEAD']) {
    for (const path of ['/artifacts/owner/repo/0123456789abcdef.art',
      '/revisions/owner/repo/tc/leanprover--lean4---v4.37.0-rc1/'+'a'.repeat(40)+'.jsonl']) {
      assert.equal((await reader.fetch(new Request('https://example.org'+path,{method}),env)).status,404);
    }
  }
  assert.deepEqual(calls,[]);
});
test('release errors hide bucket details and bodies stream directly', async () => {
  const {env}=fixture();
  const url='https://example.org/'+prefix+'v1/tools.tar.gz';
  const stream=new ReadableStream({start(controller){controller.enqueue(new TextEncoder().encode('abc'));controller.close();}});
  env.RELEASES.get=async()=>({size:3,body:stream,httpEtag:'"abc"',writeHttpMetadata(){}});
  const result=await reader.fetch(new Request(url),env);
  assert.equal(result.body,stream);assert.equal(await result.text(),'abc');
  env.RELEASES.get=async()=>null;
  assert.equal((await reader.fetch(new Request(url),env)).status,404);
  env.RELEASES.get=async()=>{throw new Error('private detail');};
  const failed=await reader.fetch(new Request(url),env);
  assert.equal(failed.status,503);assert.doesNotMatch(await failed.text(),/private detail/);
});
