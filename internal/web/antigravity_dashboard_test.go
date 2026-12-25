package web

import "testing"

func TestAntigravityDashboardQuotaAndSwitch(t *testing.T) {
	dashboardScript(t, `
const ids=['gemini_5h','gemini_weekly','third_party_5h','third_party_weekly'];
const base={tool:'antigravity',stable_id:'synthetic-account',email:'fixture@example.test',class:'ok',used_pct:40,buckets:ids.map((id,i)=>({id,used_pct:[100,20,40,30][i]}))};
const tool={tool:'antigravity',capabilities:{capture:{available:true},probe:{available:true},switch:{available:true},login:{available:false,command:'qswitch run antigravity'}}};
let html=accountHTML(base,tool);
assert(html.includes('Gemini'));assert(html.includes('第三方模型'));assert(html.includes('两组额度都耗尽'));
assert(html.includes('已用 100%'));assert(html.includes('已用 40%'));assert.equal(quotaClass(base),'ok');
for(let missing=0;missing<4;missing++){
 const ac={...base,buckets:base.buckets.filter((_,i)=>i!==missing)};
 assert.equal(quotaClass(ac),'unknown');html=accountHTML(ac,tool);
 assert(html.includes('用量未知'));assert(html.includes('暂不自动切换'));assert.equal(quotaBuckets(ac).length,4);
}

html=bucketHTML({...base,class:'unknown',buckets:[]});
assert.equal((html.match(/class="dk-meter unknown"/g)||[]).length,4);assert(!html.includes('已用 0%'));
html=accountHTML({...base,quota_stale:true,last_probe_class:'unknown',last_quota_at:1790000000,last_probe_at:1790003600},tool);
assert(html.includes('显示历史用量'));assert(html.includes('已用 40%'));assert(!accountStatus({...base,quota_stale:true}).includes('dk-badge ok'));
assert.equal(usedText(99.99,'antigravity'),'已用 99%');
const inactive={...base,buckets:[...base.buckets.slice(0,2),{id:ids[2],class:'disabled'},{id:ids[3],used_pct:100}]};
html=accountHTML(inactive,tool);
assert(html.includes('当前不适用'));assert.equal(quotaClass(inactive),'ok');
assert(!html.includes('用量未知'));assert(!html.includes('已用 0%'));assert(!html.includes('暂不自动切换'));
const partial={...base,class:'unknown',quota_stale:true,last_probe_source:'http',last_probe_at:1900000000,buckets:[{id:ids[1],used_pct:73,observed_at:1900000000}]};
html=accountHTML(partial,tool);
assert(html.includes('已用 73%'));assert(html.includes('部分用量'));assert(!html.includes('历史额度'));assert(html.includes('暂不自动切换'));
assert(!accountStatus({...partial,buckets:[]}).includes('历史额度'));
assert(partialAntigravity({...partial,last_probe_source:'antigravity_native'}));
assert(!partialAntigravity({...partial,last_probe_source:'credentials'}));
assert(!partialAntigravity({...partial,last_probe_at:partial.last_probe_at+1}));
assert(!partialAntigravity({...partial,buckets:[{...partial.buckets[0],resets_at:1}]}));
const denied={...base,class:"subscription_required",quota_stale:true,buckets:[]};
html=accountHTML(denied,tool);
assert(html.includes("需要订阅"));assert(html.includes("适用的订阅"));
for(const unwanted of ["重新登录","用量未知","历史额度","已用 0%"]) assert(!html.includes(unwanted));
assert(probeFeedback({class:denied.class,source:"http"},"antigravity","id").includes("适用的订阅"));
assert(probeFeedback({tools:[{tool:"antigravity",accounts:[base,denied]}]},"antigravity","").includes("1 个账号需要订阅"));
const note=switchNote({tool:'antigravity',busy:true,pending_to:'synthetic-target',accounts:[]});
assert(note.includes('等待桌面 App 和 CLI 会话空闲'));assert(note.includes('再次核验两组额度'));assert(!note.includes('重启'));
const stuck=switchNote({tool:'antigravity',busy:true,pending_to:'synthetic-target',awaiting_cli_exit:[111,222],blocked_by_pid:[111,222,333]});
const external=switchNote({tool:'antigravity',busy:true,unmanaged_cli:[345]});
assert(external.includes("未受管") && external.includes("345") && !external.includes("等待桌面"));
assert(stuck.includes("111、222") && stuck.includes("自动重试") && !stuck.includes("333") && !stuck.includes("等待桌面"));
assert(loginGuidance(tool).includes('qswitch run antigravity'));
assert(switchImpact('antigravity').includes('不重启客户端'));assert(!switchImpact('antigravity').includes('无缝'));
`)
}

func TestAntigravityUnknownQuotaEndpointHasSpecificGuidance(t *testing.T) {
	dashboardScript(t, `
const notice='无法确认 Antigravity 的额度服务入口；请启动已配置的客户端后刷新。';
const account={tool:'antigravity',stable_id:'endpoint-fixture',email:'endpoint@example.test',class:'unknown',quota_stale:true,last_probe_class:'unknown',last_probe_source:'endpoint_unknown',last_probe_at:1790003600,last_quota_at:1790000000,buckets:[]};
const tool={tool:'antigravity',capabilities:{probe:{available:true},switch:{available:true}}};
assert(quotaNote(account).includes(notice));
const html=accountHTML(account,tool);assert(html.includes(notice));assert(html.includes('暂不自动切换'));
assert(!html.includes('已用 0%'));assert(!html.includes('认证已失效'));assert(!html.includes('请重新登录'));
assert(html.includes('<dt>查询来源</dt><dd>'+notice+'</dd>'));
assert.equal(probeFeedback({class:'unknown',updated:false,source:'endpoint_unknown'},'antigravity','endpoint-fixture'),notice);
assert(probeFeedback({tools:[{...tool,accounts:[account]}]},'antigravity','').includes(notice));
assert(!quotaNote({...account,last_probe_source:'http'}).includes(notice));
assert(!quotaNote({...account,tool:'codex'}).includes(notice));
const models={...account,last_probe_source:'antigravity_models'};
assert(accountHTML(models,tool).includes('云端只返回了各模型的用量'));
assert(!accountHTML(models,tool).includes('已用 0%'));
assert(quotaNote({...account,last_probe_source:'antigravity_native'}).includes('查询时已核对邮箱'));
assert(!probeFeedback({class:'unknown',updated:false,source:'http'},'antigravity','endpoint-fixture').includes(notice));
`)
}
