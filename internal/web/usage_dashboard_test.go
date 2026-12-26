package web

import "testing"

const usageFixtures = environmentFixtures + `
const spent=(tool,name,cost,more={})=>({tool,name,input:1000,output:200,cache_read:3000,cache_write:0,cache_write_long:0,requests:4,cost,...more});
const usageReport=(more={})=>({from:1697414400,until:1700006400,zone:'UTC',days:[{...spent('claude','',12.3),day:'2023-11-14',limits:1}],models:[spent('claude','claude-opus-5',12.3)],projects:[spent('claude','shop',12.3)],
 accounts:[{tool:'claude',id:'acc-a',label:'a@example.test',plan:'Pro',live:true,windows:[{window:'weekly',name:'周额度',period:'week',settled:2,average:15,full:0,cycles:[
  {start:1698000000,end:1698604800,used:10,ended:'reset'},{start:1698604800,end:1699209600,used:0,ended:'none'},{start:1699209600,end:1699814400,used:20.9,ended:'early',unsure:true,limits:1,switches:2},{start:1699814400,end:1700419200,used:5,ended:'open'}]},
  {window:'5h',name:'5 小时',period:'5h',settled:9,average:30,full:1}],limits:1,limited_for:7200,switches:2}],
 limits:[{tool:'claude',account:'acc-a',label:'a@example.test',window:'5 小时',from:1699900000,until:1699907200}],switches:[{at:1699900000,tool:'claude',from:'a',to:'b',reason:'exhausted'}],
 findings:[{kind:'low',tool:'claude',account:'acc-a',text:'连续 4 周用不到 20%'}],prices_as_of:'2026-12-26',scan:{running:false,files:0,files_done:0,bytes:0,bytes_done:0,last_at:1700000000},...more});
const usageFetch=(answer)=>async(path,opts)=>path.includes('/usage')?answer(path,opts):normalFetch(path,opts);
const page=()=>$('root').innerHTML;
const act=(dataset)=>onClick({target:{closest:s=>s==='[data-act]'?{dataset}:null},preventDefault(){}});
`

func TestUsageViewShowsWhatWasUsed(t *testing.T) {
	dashboardScript(t, usageFixtures+`
(async()=>{
 const asked=[];
 setFetch(usageFetch(path=>{asked.push(path);return response(usageReport())}));
 selectView('usage');
 assert(page().includes('正在读取用量'));assert.equal(location.hash,'#usage');
 await settle();
 assert.equal(asked.length,1);assert(asked[0].startsWith(entries[0].api_base+'usage?days=30&tz='));
 const html=page();
 for(const text of ['$12.3','不是账单','周额度','平均用掉 15%，浪费 85%','没有观测','用掉 20%，提前重置，最后一段没有观测，可能更多，撞限额 1 次，切走 2 次','用掉 5%，进行中','近 30 天撞限额 1 次，共 2 小时，切走 2 次','5 小时窗口 9 个，平均用掉 30%，用满 1 个','连续 4 周用不到 20%','shop','claude-opus-5'])assert(html.includes(text),text);
 assert.equal((html.match(/class="bar /g)||[]).length+(html.match(/class="bar"/g)||[]).length,30+30+4+24);
 render();await settle();assert.equal(asked.length,1,'drawing again must not ask again');
 await act({act:'usage-show',days:'90'});await settle();
 assert.equal(location.hash,'#usage/90');assert(asked[1].includes('days=90'));assert(page().includes('每周折算金额'));
 await act({act:'usage-show',tool:'codex'});await settle();
 assert.equal(location.hash,'#usage/90/codex');assert.equal(asked.length,2,'a tool is picked from what is there');
 assert(!page().includes('shop'));assert(page().includes('近 90 天没有会话日志'));
 clearTimeout(ui.overviewTimer);
})().catch(e=>{console.error(e);process.exitCode=1});
`)
}

func TestUsageViewKeepsItsPlaceInTheAddress(t *testing.T) {
	dashboardScript(t, usageFixtures+`
(async()=>{
 setFetch(usageFetch(()=>response(usageReport())));
 for(const [hash,days,tool,kept] of [['#usage/90/claude',90,'claude','#usage/90/claude'],['#usage',30,'','#usage'],['#usage/7',7,'','#usage/7'],['#usage/12/claude',30,'claude','#usage/30/claude'],['#usage/x',30,'','#usage']]){
  location.hash=hash;await routeFromURL();await settle();
  assert.equal(state.view,'usage');assert.deepEqual([state.usage.days,state.usage.tool],[days,tool],hash);assert.equal(location.hash,kept);
 }
 // The other pages are where they were, with and without accounts.
 location.hash='#codex';await routeFromURL();await settle();assert.equal(state.view,'codex');assert.equal(location.hash,'#codex');assert(!page().includes('折算'));
 state.overview={instance:info(A),tools:[]};assert.equal(normalizedView('usage'),'usage');assert.equal(normalizedView('environments'),'environments');
 clearTimeout(ui.overviewTimer);
})().catch(e=>{console.error(e);process.exitCode=1});
`)
}

func TestUsageViewStates(t *testing.T) {
	dashboardScript(t, usageFixtures+`
(async()=>{
 const nothing={days:[],models:[],projects:[],accounts:[],limits:[],switches:[],findings:[]};
 let answer=()=>response(usageReport(nothing));
 setFetch(usageFetch(()=>answer()));
 selectView('usage');await settle();assert(page().includes('还没有用量'));assert(!page().includes('$0'));
 // The first reading of the logs is followed; nothing is called empty meanwhile.
 answer=()=>response(usageReport({...nothing,scan:{running:true,files:9,files_done:3,bytes:1000,bytes_done:420,last_at:0}}));
 await act({act:'usage-retry'});await settle();
 assert(page().includes('已完成 42%'));assert(!page().includes('没有会话日志'));assert(state.usage.timer);clearTimeout(state.usage.timer);
 // Without a price there is no amount, and a part without one is said to be missing.
 answer=()=>response(usageReport({days:[{...spent('kimi','',0,{unpriced:4200}),day:'2023-11-14'}],models:[spent('kimi','k9',0,{unpriced:4200})],projects:[spent('kimi','shop',0,{unpriced:4200}),spent('claude','web',3,{unpriced:10})]}));
 await act({act:'usage-retry'});await settle();
 assert(page().includes('没有公开价'));assert(page().includes('4200 token 来自没有公开价的模型'));assert(page().includes('$3.0+'));
 // A failure keeps what was there, and says so.
 answer=()=>response({error:'磁盘已满'},500);
 await act({act:'usage-retry'});await settle();
 assert(page().includes('没有读到最新用量'));assert(page().includes('磁盘已满'));assert(page().includes('没有公开价'));
 state.usage.reports.clear();
 for(const [body,text] of [[{error:'未知环境或接口'},'更新网关配置后可用'],[null,'升级后可用']]){ // an older node answers in plain text
  answer=()=>({...response(body,404),json:async()=>{if(!body)throw new SyntaxError('not JSON');return body}});await act({act:'usage-retry'});await settle();assert(page().includes('读不到用量'));assert(page().includes(text),text);
 }
 answer=()=>response({days:[]});await act({act:'usage-retry'});await settle();assert(page().includes('不完整'));
 // Names come from folders, logs and accounts.
 answer=()=>response(usageReport({projects:[spent('claude','<img onerror=bad>',1)],models:[spent('claude','"><script>',1)],findings:[{kind:'low',tool:'claude',text:'<b>x</b>'}]}));
 await act({act:'usage-retry'});await settle();
 for(const bad of ['<img','<script','<b>x'])assert(!page().includes(bad),bad);
 clearTimeout(ui.overviewTimer);clearTimeout(state.usage.timer);
})().catch(e=>{console.error(e);process.exitCode=1});
`)
}

func TestUsageStaysWithItsEnvironment(t *testing.T) {
	dashboardScript(t, usageFixtures+`
(async()=>{
 const late=deferred(),file=deferred();const from=[];
 setFetch(usageFetch((path,opts)=>{from.push(opts.headers['X-Qswitch-Instance']);if(path.includes('export'))return file.promise;return path.includes(A)?late.promise:response(usageReport({projects:[spent('claude','beta-project',1)]}))}));
 selectView('usage');const exported=act({act:'usage-export',kind:'tokens',format:'csv'});
 await switchEnvironment(B);await settle();
 assert.equal(state.view,'usage');assert(page().includes('beta-project'));
 late.resolve(response(usageReport({projects:[spent('claude','alpha-project',1)]})));await settle();
 assert(page().includes('beta-project'));assert(!page().includes('alpha-project'),'a late answer must not show under another environment');
 assert.deepEqual([...new Set(from)],[A,B]);
 file.resolve(response({error:'x'},500));await exported;
 assert.equal(state.usage.exporting,false);assert.equal($('toasts').children[0].textContent,'没有导出：x','what was asked for is answered, wherever the page is by now');
 clearTimeout(ui.overviewTimer);clearTimeout(state.usage.timer);
})().catch(e=>{console.error(e);process.exitCode=1});
`)
}

func TestUsageExportReportsItsResult(t *testing.T) {
	dashboardScript(t, usageFixtures+`
(async()=>{
 let saved=null;
 globalThis.Blob=class{constructor(parts,o){saved={text:parts.join(''),type:o.type}}};
 URL.createObjectURL=()=>'blob:x';URL.revokeObjectURL=()=>{};
 const make=document.createElement;let link;document.createElement=(tag)=>{const el=make(tag);if(tag==='a'){link=el;el.click=()=>{el.clicked=true}}return el};
 let answer=()=>response({name:'qswitch-tokens.csv',text:'day,cost\n'});const asked=[];
 setFetch(usageFetch(path=>{if(!path.includes('export'))return response(usageReport());asked.push(path);return answer()}));
 selectView('usage');await settle();
 const wait=deferred();answer=()=>wait.promise;
 const first=act({act:'usage-export',kind:'tokens',format:'csv'});await settle();
 assert($('toolActions').innerHTML.includes('导出中'));await act({act:'usage-export',kind:'tokens',format:'csv'});assert.equal(asked.length,1);
 wait.resolve(response({name:'qswitch-tokens.csv',text:'day,cost\n'}));await first;
 assert(asked[0].includes('usage/export?kind=tokens&format=csv&days=30&tz='));assert(link.clicked);assert.equal(link.download,'qswitch-tokens.csv');
 assert.deepEqual(saved,{text:'\ufeffday,cost\n',type:'text/csv'});assert.equal($('toasts').children[0].textContent,'已导出 qswitch-tokens.csv');
 answer=()=>response({error:'磁盘已满'},500);await act({act:'usage-export',kind:'cycles',format:'json'});
 assert($('toasts').children[1].textContent.startsWith('没有导出：'));assert(!$('toolActions').innerHTML.includes('导出中'));
 clearTimeout(ui.overviewTimer);clearTimeout(state.usage.timer);
})().catch(e=>{console.error(e);process.exitCode=1});
`)
}
