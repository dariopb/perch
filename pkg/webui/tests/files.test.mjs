import test from 'node:test';
import assert from 'node:assert/strict';
import {availableOperations,textPreview,filePreview} from '../static/js/files.js';
import {API} from '../static/js/core.js';

test('workspace files open as safe literal text; binary formats stay download-only',()=>{
 const text='<script>literal</script>\nsource code';const data=Buffer.from(text).toString('base64');
 assert.equal(filePreview({contentType:'text/html',data}).text,text);
 assert.equal(filePreview({contentType:'application/octet-stream',data}).text,text);
 assert.equal(filePreview({contentType:'application/octet-stream',data:'AA=='}).kind,'file');
 assert.equal(filePreview({contentType:'application/pdf',data:Buffer.from('%PDF-1.4').toString('base64')}).kind,'file');
 assert.throws(()=>filePreview({contentType:'image/png',data}),/format/);
});

test('change operations require advertised idle accept/reject and exact scope',()=>{
 const state={status:'ready',files:[{id:'file'}],operations:[{id:'accept',status:'idle',scopes:['changeset']},{id:'reject',status:'idle',scopes:['resource']},{id:'revert',status:'idle',scopes:['changeset','resource']},{id:'reject',status:'running',scopes:['changeset']}]};
 assert.deepEqual(availableOperations({state}).map(x=>x.id),['accept']);
 assert.deepEqual(availableOperations({state},'file').map(x=>x.id),['reject']);
 assert.deepEqual(availableOperations({state:{...state,status:'computing'}}),[]);
 assert.deepEqual(availableOperations({state:{...state,files:[]}}),[]);
 assert.deepEqual(availableOperations({state:{...state,files:[{status:1}]}}),[]);
});
test('before after previews stay literal text with bounded valid UTF-8',()=>{
 const text='<script>alert(1)</script>\n{"id":9007199254740993}';
 assert.equal(textPreview({contentType:'text/html',data:Buffer.from(text).toString('base64')}),text);
 assert.match(textPreview({contentType:'image/svg+xml',data:'AA=='}),/Binary/);
 assert.match(textPreview({contentType:'text/plain',data:'/w=='}),/not valid UTF-8/);
 assert.throws(()=>textPreview({contentType:'text/plain',data:Buffer.alloc(4*1024*1024+1).toString('base64')}),/4 MiB/);
});
test('binary downloads share existing same-origin auth CSRF and JSON error handling',async()=>{
 let sent;const blob=new Blob(['fixture']);
 const api=new API('http://localhost/mount/',async(url,options)=>{sent={url,options};return {ok:true,blob:async()=>blob};});api.csrf='fixture-csrf';
 assert.equal(await api.request('hosts/h/sessions/s/files/download','POST',{root:0,paths:['a #%.txt']},'fixture-key',true),blob);
 assert.equal(sent.options.headers['X-CSRF-Token'],'fixture-csrf');assert.equal(sent.options.credentials,'same-origin');assert.equal(sent.options.cache,'no-store');assert(!sent.url.includes('a #%.txt'));
 api.fetcher=async()=>({ok:false,status:403,text:async()=>JSON.stringify({error:{code:'forbidden',message:'Denied'}})});
 await assert.rejects(api.request('hosts/h/sessions/s/files/download','POST',{},'key',true),e=>e.status===403&&e.code==='forbidden');
});
