'use strict';
// GLBX CI viewer. Data comes from glbx-ci-ui: the latest run snapshot (polled
// while the run is active) and on-demand build/rebuild log blobs proxied from
// the registry.
(()=>{
const $=id=>document.getElementById(id);
const labels={cached:'Cached',success:'Success',failure:'Failed',blocked:'Blocked',running:'Running',pending:'Pending'},colors={cached:'#a89984',running:'#458588',success:'#98971a',failure:'#cc241d',blocked:'#d65d0e',pending:'#fbf1c7'},types={'debian-pkg-build':'Package build','debian-binary-pkg':'Binary package','tooling-pkg-build':'Tooling build','rootfs':'Root filesystem','image':'Image'};
const statuses=Object.keys(labels), precedence=['failure','blocked','running','pending','success','cached'];
const fmt=n=>n.toLocaleString('en-US');const esc=s=>String(s).replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
const dot=s=>`<span class="dot ${s}" style="--c:${colors[s]}"></span>`;const statusHTML=s=>`<span class="status ${s}" style="--c:${colors[s]}">${dot(s)}${labels[s]}</span>`;
const phaseLabels=["Build","Rebuild","Publish"];const phaseDescriptions=["Build and upload blobs","Rebuild and verify reproducibility","Publish artifact cache alias"];const stagesHTML=n=>n.phases.map((state,i)=>`<span class="stage ${state}" style="--c:${colors[state]||'#7c6f64'}" title="${phaseDescriptions[i]}: ${labels[state]||'Not started'}"><span class="dot"></span>${phaseLabels[i]}</span>`).join('<span class="stage-arrow">›</span>');

// ---------------------------------------------------------------------------
// Run data. DATA is the static presentation graph of the run (layout computed
// once by the scheduler); snap is the latest snapshot.
let runId='', snap=null, DATA=null, nodes=[], order=[], groups=new Map(), byKey=new Map();
const counts=Object.fromEntries(statuses.map(s=>[s,0]));
const statButtons={};
for(const s of statuses){const b=document.createElement('button');b.className='stat';b.title=`Filter ${labels[s].toLowerCase()} targets`;b.onclick=()=>{$('filter').value=$('filter').value===s?'all':s;applyFilters()};$('stats').append(b);statButtons[s]=b;const o=document.createElement('option');o.value=s;o.textContent=labels[s];$('filter').append(o)}
function renderSummary(){
  const total=nodes.length;
  $('bar').innerHTML=total?statuses.map(s=>`<span title="${labels[s]}: ${counts[s]}" style="width:${100*counts[s]/total}%;background:${colors[s]}"></span>`).join(''):'';
  for(const s of statuses)statButtons[s].innerHTML=`${dot(s)}<strong>${fmt(counts[s])}</strong> ${labels[s]}`;
}

function initGraph(g){
  DATA=g;
  nodes=g.nodes.map((n,id)=>({id,key:n[0],name:n[1],group:n[2],type:n[3],arch:n[4],x:n[5],y:n[6],status:'pending',pred:[],succ:[],phases:[]}));
  byKey=new Map(nodes.map(n=>[n.key,n.id]));
  for(const [a,b] of g.edges){nodes[a].succ.push(b);nodes[b].pred.push(a)}
  order=g.order;order.forEach((id,i)=>nodes[id].order=i+1);
  groups=new Map();for(const id of order){const n=nodes[id];if(!groups.has(n.group))groups.set(n.group,{key:n.group,ids:[]});groups.get(n.group).ids.push(id)}
  // Architecture filter options from the target metadata.
  const arches=[...new Set(nodes.map(n=>n.arch).filter(Boolean))].sort();const sel=$('arch'),keep=sel.value;
  sel.replaceChildren(new Option('All arches','all'),...arches.map(a=>new Option(a,a)));sel.value=arches.includes(keep)?keep:'all';
  matching=new Set(order);
  resize();fit(true);
}

function applySnapshot(s){
  if(!s.graph||!s.graph.nodes)return;
  if(!DATA||DATA.id!==s.graph.id||DATA.nodes.length!==s.graph.nodes.length)initGraph(s.graph);
  snap=s;
  for(const k of statuses)counts[k]=0;
  for(const n of nodes){
    n.status=labels[s.states[n.id]]?s.states[n.id]:'pending';counts[n.status]++;
    const st=s.stages&&s.stages[n.id];
    n.phases=(n.status==='running'||n.status==='success'||n.status==='failure')&&st&&st[0]?st:[];
  }
  renderHeader(s.metadata||{});
  renderSummary();
  $('placeholder').classList.remove('show');
  applyFilters();
  if($('modal').open)refreshDetails();
  // A details card named in the URL opens once its target is known.
  if(pendingKey){if(openKey(pendingKey))pendingKey='';else if(s.finished)pendingKey=''}
}

// Run identity: repository, trigger context, commit and run number.
function link(text,url,cls){const t=cls?`<span class="${cls}">${esc(text)}</span>`:esc(text);return url&&/^https:\/\//.test(url)?`<a href="${esc(url)}" target="_blank" rel="noopener">${t}</a>`:t}
function renderHeader(m){
  $('repo').innerHTML=m.repository?link(m.repository,m.repository_url):'';
  const parts=[];
  if(m.pr_number)parts.push(`<span>${link('Pull request #'+m.pr_number,m.pr_url)}</span>`);
  else if(m.ref){const ev={push:'Push',workflow_dispatch:'Manual',schedule:'Scheduled',merge_group:'Merge queue'}[m.event]||(m.event?m.event[0].toUpperCase()+m.event.slice(1).replace(/_/g,' '):'Branch');parts.push(`<span>${esc(ev)} ${link(m.ref,m.ref_url,'mono')}</span>`)}
  if(m.commit)parts.push(`<span>Commit ${link(m.commit.slice(0,7),m.commit_url,'mono')}</span>`);
  if(m.run_number)parts.push(`<span>${link('Run #'+m.run_number+(m.run_attempt>1?' (attempt '+m.run_attempt+')':''),m.run_url)}</span>`);
  $('runmeta').innerHTML=parts.join('<span class="sep">·</span>');
  document.title=m.repository?`${m.repository} · GLBX build viewer`:'GLBX · Build viewer';
}

// ---------------------------------------------------------------------------
// Grouped artifact tree.
let archFilter="all",selected=-1,selectedGroup=null,hover=-1,matching=new Set(),visibleGroups=[],rowById=new Map(),groupRows=new Map(),navigation=[];
const inArch=n=>archFilter==='all'||n.arch===archFilter;
function renderRows(){const wrap=$('tablewrap'), oldScroll=wrap.scrollTop;rowById=new Map();groupRows=new Map();navigation=[];const rows=[];for(const g of visibleGroups){const open=g.key===selectedGroup;rows.push(`<tr class="group-row ${open?'selected':''}" data-group="${esc(g.key)}" tabindex="-1" aria-expanded="${open}" aria-selected="${open&&selected<0}"><td>${statusHTML(g.status)}</td><td><span class="chevron">${open?'▾':'▸'}</span><span class="groupname">${esc(g.key)}</span></td><td></td><td></td></tr>`);navigation.push({group:g.key,id:-1});if(open){for(const id of g.ids){if(!matching.has(id))continue;const n=nodes[id];rows.push(`<tr class="target ${selected===id?'selected':''}" data-id="${id}" tabindex="-1" aria-selected="${selected===id}"><td>${statusHTML(n.status)}</td><td><span class="indent">↳</span></td><td class="targetkey" title="${esc(n.key)}">${esc(n.key)}</td><td><div class="stages">${stagesHTML(n)}</div></td></tr>`);navigation.push({group:g.key,id})}}}$('rows').innerHTML=rows.join('');for(const tr of $('rows').children){if(tr.hasAttribute('data-id'))rowById.set(+tr.dataset.id,tr);else groupRows.set(tr.dataset.group,tr)}wrap.scrollTop=oldScroll;$('empty').style.display=visibleGroups.length||!DATA?'none':'block';}
function updateSelection(){const n=nodes[selected];$('details').disabled=!n;$('graphSel').innerHTML=n?`<span class="selection-name mono">${esc(n.key)}</span> · ${statusHTML(n.status)}`:selectedGroup!==null?`<span class="selection-name">${esc(selectedGroup)}</span>`:'';invalidate()}
function applyFilters(){const oldArch=archFilter;archFilter=$('arch').value;if(oldArch!==archFilter){hover=-1;showTip(-1,0,0);dirtyEdges=true}for(const g of groups.values())g.status=precedence.find(s=>g.ids.some(id=>inArch(nodes[id])&&nodes[id].status===s));const s=$('filter').value,q=$('search').value.trim().toLowerCase();matching=new Set(order.filter(i=>{const n=nodes[i];return inArch(n)&&(s==='all'||n.status===s)&&(!q||n.key.toLowerCase().includes(q)||n.name.toLowerCase().includes(q)||n.group.toLowerCase().includes(q))}));visibleGroups=[...groups.values()].filter(g=>g.ids.some(id=>matching.has(id))).sort((a,b)=>a.key.localeCompare(b.key,"en",{sensitivity:"base"})||a.key.localeCompare(b.key,"en"));$('listCount').textContent=DATA?`Artifacts (${fmt(nodes.filter(inArch).length)})`:'Artifacts';if(selectedGroup!==null&&!visibleGroups.some(g=>g.key===selectedGroup)){selectedGroup=null;selected=-1}else if(selected>=0&&!matching.has(selected))selected=-1;renderRows();updateSelection()}
$('search').addEventListener('input',applyFilters);$('filter').addEventListener('change',applyFilters);$('arch').addEventListener('change',applyFilters);
function scrollRow(row){const wrap=$('tablewrap');if(!row)return;const rr=row.getBoundingClientRect(),wr=wrap.getBoundingClientRect();if(rr.top<wr.top+32||rr.bottom>wr.bottom){wrap.scrollTop+=rr.top-wr.top-(wr.height-rr.height)/2}}
function selectGroup(key,toggle=true){if(toggle&&selectedGroup===key){selectedGroup=null;selected=-1}else{selectedGroup=key;selected=-1}renderRows();updateSelection();if(selectedGroup!==null)scrollRow(groupRows.get(selectedGroup));}
function select(id,source='graph'){if(id<0||!nodes[id])return;if(!matching.has(id)){$('search').value='';$('filter').value='all';if(!inArch(nodes[id]))$('arch').value='all';applyFilters()}selected=id;selectedGroup=nodes[id].group;renderRows();updateSelection();scrollRow(rowById.get(id));if(source!=='graph')ensureVisible(nodes[id]);}
function clearSelection(){selected=-1;selectedGroup=null;renderRows();updateSelection()}
$('rows').addEventListener('click',e=>{const tr=e.target.closest('tr');if(!tr)return;if(tr.hasAttribute('data-id'))select(+tr.dataset.id,'list');else if(tr.hasAttribute('data-group'))selectGroup(tr.dataset.group)});

// ---------------------------------------------------------------------------
// Canvas graph, world-space positions from the scheduler's layout.
const canvas=$('graph'), ctx=canvas.getContext('2d');const edgeCanvas=document.createElement('canvas'),ec=edgeCanvas.getContext('2d');let vw=1,vh=1,dpr=1,scale=1,fitScale=1,tx=0,ty=0,frame=0,dirtyEdges=true,drag=null;
function invalidate(edges=false){if(edges)dirtyEdges=true;if(!frame)frame=requestAnimationFrame(draw)}
function fit(all=false){if(!DATA)return;fitScale=Math.max(.02,Math.min((vw-38)/DATA.width,(vh-38)/DATA.height));scale=fitScale;tx=(vw-DATA.width*scale)/2;ty=(vh-DATA.height*scale)/2;invalidate(true)}
function resize(){const r=canvas.getBoundingClientRect();if(!r.width||!r.height)return;vw=r.width;vh=r.height;dpr=Math.min(window.devicePixelRatio||1,2);canvas.width=Math.round(vw*dpr);canvas.height=Math.round(vh*dpr);edgeCanvas.width=canvas.width;edgeCanvas.height=canvas.height;fit(true)}
new ResizeObserver(resize).observe($('grapharea'));
function sx(n){return n.x*scale+tx}function sy(n){return n.y*scale+ty}function transform(c){c.setTransform(dpr,0,0,dpr,0,0)}function clear(c){transform(c);c.clearRect(0,0,vw,vh)}
function edgePath(c,a,b){const x=sx(a),y=sy(a),xx=sx(b),yy=sy(b);if(Math.max(x,xx)<-5||Math.min(x,xx)>vw+5||Math.max(y,yy)<-5||Math.min(y,yy)>vh+5)return;c.moveTo(x,y);c.lineTo(xx,yy)}
function drawBase(){clear(ec);if(DATA){ec.strokeStyle='rgba(168,153,132,0.015)';ec.lineWidth=.65;ec.beginPath();for(const [a,b] of DATA.edges)if(inArch(nodes[a])&&inArch(nodes[b]))edgePath(ec,nodes[a],nodes[b]);ec.stroke()}dirtyEdges=false}
function circle(n,r){ctx.beginPath();ctx.arc(sx(n),sy(n),r,0,Math.PI*2)}
function draw(){frame=0;if(dirtyEdges)drawBase();clear(ctx);ctx.drawImage(edgeCanvas,0,0,vw,vh);const active=selected;
// Highlight direct dependencies according to their current execution state.
// A blocked dependency cannot satisfy the selected node, so it is red as well.
if(active>=0){const n=nodes[active];const stateColor=s=>s==='cached'||s==='success'?'#98971a':s==='failure'||s==='blocked'?'#cc241d':'#d79921';
 for(const color of ['#98971a','#cc241d','#d79921']){ctx.strokeStyle=color;ctx.globalAlpha=.88;ctx.lineWidth=1.5;ctx.beginPath();for(const id of n.pred)if(stateColor(nodes[id].status)===color)edgePath(ctx,nodes[id],n);ctx.stroke()}
 ctx.strokeStyle='#458588';ctx.globalAlpha=.86;ctx.lineWidth=1.5;ctx.beginPath();for(const id of n.succ)edgePath(ctx,n,nodes[id]);ctx.stroke();ctx.globalAlpha=1;
}
let rad=Math.max(1.65,Math.min(7,5.5*scale));for(const n of nodes){if(!inArch(n))continue;let x=sx(n),y=sy(n);if(x<-10||x>vw+10||y<-10||y>vh+10)continue;ctx.globalAlpha=!matching.has(n.id)?.13:1;ctx.fillStyle=colors[n.status];circle(n,rad);ctx.fill();}ctx.globalAlpha=1;
if(selected>=0){const n=nodes[selected];ctx.strokeStyle='#ebdbb2';ctx.lineWidth=1.6;circle(n,rad+4);ctx.stroke();ctx.fillStyle=colors[n.status];circle(n,rad+1);ctx.fill()}
if(hover>=0&&hover!==selected&&nodes[hover]){ctx.strokeStyle='#d5c4a1';ctx.lineWidth=1.1;circle(nodes[hover],rad+3);ctx.stroke()}
$('zoomText').textContent=Math.round(scale/fitScale*100)+'%';}
function hit(x,y){let best=-1,dist=Math.max(3,Math.min(11,5.5*scale+3))**2;for(const n of nodes){if(!inArch(n))continue;let d=(sx(n)-x)**2+(sy(n)-y)**2;if(d<dist){dist=d;best=n.id}}return best}
function coords(e){const r=canvas.getBoundingClientRect();return [e.clientX-r.left,e.clientY-r.top]}
function showTip(id,x,y){const t=$('tip');if(id<0){t.style.display='none';return}const n=nodes[id];t.innerHTML=`<strong>${esc(n.key)}</strong>${statusHTML(n.status)}`;t.style.display='block';t.style.left=Math.max(4,Math.min(x+12,vw-t.offsetWidth-5))+'px';t.style.top=Math.max(4,Math.min(y+12,vh-t.offsetHeight-5))+'px'}
function zoomAt(f,x,y){if(!DATA)return;const old=scale;scale=Math.max(Math.min(fitScale*.55,(vh-50)/DATA.height*.8),Math.min(fitScale*22,scale*f));tx=x-(x-tx)*scale/old;ty=y-(y-ty)*scale/old;hover=-1;showTip(-1,0,0);invalidate(true)}
function ensureVisible(n){const x=sx(n),y=sy(n);if(x<12||x>vw-12||y<30||y>vh-12){tx=vw/2-n.x*scale;ty=vh/2-n.y*scale;invalidate(true)}}
canvas.addEventListener('wheel',e=>{e.preventDefault();const [x,y]=coords(e);zoomAt(Math.exp(-e.deltaY*.0015),x,y)},{passive:false});canvas.addEventListener('pointerdown',e=>{if(e.button!==0)return;const [x,y]=coords(e);drag={x,y,tx,ty,moved:false};canvas.setPointerCapture(e.pointerId);canvas.classList.add('drag');showTip(-1,0,0)});canvas.addEventListener('pointermove',e=>{const [x,y]=coords(e);if(drag){if(Math.hypot(x-drag.x,y-drag.y)>3)drag.moved=true;if(drag.moved){tx=drag.tx+x-drag.x;ty=drag.ty+y-drag.y;hover=-1;invalidate(true)}return}const id=hit(x,y);if(id!==hover){hover=id;invalidate()}canvas.style.cursor=id>=0?'pointer':'grab';showTip(id,x,y)});canvas.addEventListener('pointerup',e=>{if(!drag)return;const [x,y]=coords(e);if(!drag.moved){const id=hit(x,y);if(id>=0)select(id,'graph');else clearSelection()}drag=null;canvas.classList.remove('drag')});canvas.addEventListener('pointercancel',()=>{drag=null;canvas.classList.remove('drag')});canvas.addEventListener('pointerleave',()=>{hover=-1;showTip(-1,0,0);invalidate()});
$('fit').onclick=()=>fit(true);$('minus').onclick=()=>zoomAt(1/1.35,vw/2,vh/2);$('plus').onclick=()=>zoomAt(1.35,vw/2,vh/2);

// ---------------------------------------------------------------------------
// Details.
let detailTarget=-1, logKind='build';
const detailOf=id=>snap&&snap.details?snap.details[String(id)]:null;
function when(t){if(!t)return'';const d=new Date(t);return isNaN(d)?'':d.toLocaleString('en-GB',{dateStyle:'medium',timeStyle:'medium'})}
function duration(a,b){if(!a||!b)return'';let s=Math.max(0,Math.round((new Date(b)-new Date(a))/1000));const h=Math.floor(s/3600),m=Math.floor(s%3600/60);s%=60;return h?`${h}h ${m}m`:m?`${m}m ${s}s`:`${s}s`}
function metaRows(n,d){
  // Always the same 2x2 grid (state, type, worker, duration) plus at most one
  // wide card: the output manifest on success, the details on failure or
  // when blocked. Failure classification sits in the state card.
  const cap=s=>s?s.charAt(0).toUpperCase()+s.slice(1):s;
  d=d||{};
  let state=statusHTML(n.status);
  if(n.status==='failure')state+=` <span class="statesub">· ${d.infra?'Infrastructure error':'Build failure'}</span>`;
  const rows=[["State",state],["Artifact type",esc(types[n.type]||n.type)]];
  rows.push(["Worker",d.worker?`<span class="mono">${esc(d.worker)}</span> <span class="muted">· ${esc(d.worker_arch||'')}${d.worker_label?' / '+esc(d.worker_label):''}</span>`:'<span class="muted">Not assigned</span>']);
  const t=d.timing||{};
  if(t.started_at||t.assigned_at){const end=t.finished_at||(snap&&!snap.finished&&n.status==='running'?new Date().toISOString():'');rows.push([t.finished_at?"Duration":"Running for",`${esc(duration(t.started_at||t.assigned_at,end))||'—'} <span class="muted">· started ${esc(when(t.started_at||t.assigned_at))}</span>`])}
  else rows.push(["Duration",'<span class="muted">Not started</span>']);
  if(d.manifest&&n.status==='success')rows.push([`Output manifest <span class="dotsep">·</span> <span class="mono">${esc(d.manifest)}</span>`,manifestHTML(n,d.manifest),true,true]);
  if(n.status==='failure'){
    const reason=cap(d.reason||(d.infra?'infrastructure error':'build failed'));
    rows.push(["Details",`<div class="detailreason">${esc(reason)}</div>${d.message?`<div class="mono detailmsg">${esc(d.message)}</div>`:''}`,true,true]);
  }
  if(n.status==='blocked'&&d.blocked_by)rows.push(["Details",`<div class="detailreason">Blocked by a dependency that could not be built</div><div class="mono detailmsg">${byKey.has(d.blocked_by)?`<a href="${esc(targetHash(d.blocked_by))}">${esc(d.blocked_by)}</a>`:esc(d.blocked_by)}</div>`,true,true]);
  return rows;
}
// Output manifests are fetched on demand through the frontend (which reads
// the manifest blob from the registry) and cached by manifest hash; they are
// immutable.
const manifestCache=new Map(); // hash -> {state:'loading'|'ok'|'error', outputs, msg}
function manifestHTML(n,hash){
  let m=manifestCache.get(hash);
  if(!m){m={state:'loading'};manifestCache.set(hash,m);loadManifest(n,hash,m)}
  if(m.state==='loading')return '<span class="muted">Loading outputs…</span>';
  if(m.state==='error')return `<span class="muted">${esc(m.msg)}</span>`;
  if(!m.outputs.length)return '<span class="muted">No outputs</span>';
  return `<div class="outputs" id="manifestList">${m.outputs.map(o=>`<div class="output"><span class="mono name">${esc(o.name)}</span><span class="mono hash">${esc(o.hash)}</span></div>`).join('')}</div>`;
}
async function loadManifest(n,hash,m){
  try{
    const resp=await fetch(`api/v1/runs/${encodeURIComponent(runId)}/manifest?target=${encodeURIComponent(n.key)}`);
    if(!resp.ok){let msg='The output listing is not available.';try{const e=await resp.json();if(e&&e.error)msg=`The output listing is not available: ${e.error}.`}catch(e){}throw new Error(msg)}
    const body=await resp.json();m.outputs=Array.isArray(body.outputs)?body.outputs:[];m.state='ok';
  }catch(e){m.state='error';m.msg=e.message||'The output listing is not available.';
    // Transient failures are retried the next time the details are rendered.
    setTimeout(()=>{if(manifestCache.get(hash)===m)manifestCache.delete(hash)},10000)}
  const t=nodes[detailTarget];const d=t&&detailOf(t.id);
  if($('modal').open&&d&&d.manifest===hash)renderDetails();
}
function renderDetails(){
  const n=nodes[detailTarget];if(!n)return;const d=detailOf(n.id);
  $('modalName').textContent=n.name;$('modalKey').textContent=n.key;
  const ml=$('manifestList'),mlTop=ml?ml.scrollTop:0;
  $('meta').innerHTML=metaRows(n,d).map(([k,v,wide,block])=>`<div class="meta${wide?' wide':''}"><small>${k}</small>${block?`<div class="metabody">${v}</div>`:`<strong>${v}</strong>`}</div>`).join('');
  if($('manifestList'))$('manifestList').scrollTop=mlTop;
  $('predLabel').textContent=`Direct dependencies (${n.pred.length})`;$('succLabel').textContent=`Direct dependents (${n.succ.length})`;
  for(const [el,list] of [[$('predList'),n.pred],[$('succList'),n.succ]]){const st=el.scrollTop;el.innerHTML=list.length?list.slice().sort((a,b)=>nodes[a].order-nodes[b].order).map(id=>`<button data-id="${id}" title="${esc(nodes[id].key)}">${dot(nodes[id].status)}${esc(nodes[id].name)} <span class="muted">· ${esc(types[nodes[id].type]||nodes[id].type)}</span></button>`).join(''):'<span class="muted">None</span>';el.scrollTop=st}
}
function openDetails(){if(selected<0)return;if(detailTarget!==selected){detailTarget=selected;setKind('build',false)}renderDetails();if(!$('modal').open)$('modal').showModal();setHashTarget(nodes[detailTarget].key);ensureLog()}
// URL fragment: #<run> or #<run>/<target key> (URI-encoded) while a details
// card is open, so a reload restores the card and links to it can be shared.
let pendingKey='';
function parseHash(){const h=location.hash.slice(1),i=h.indexOf('/');let run=i<0?h:h.slice(0,i),key='';try{run=decodeURIComponent(run);key=i<0?'':decodeURIComponent(h.slice(i+1))}catch(e){}return {run,key}}
function targetHash(key){return '#'+encodeURIComponent(runId)+(key?'/'+encodeURIComponent(key):'')}
function setHashTarget(key){const h=targetHash(key);if(location.hash!==h)history.replaceState(null,'',h)}
function openKey(key){const id=byKey.get(key);if(id===undefined)return false;select(id,'url');openDetails();return true}
function refreshDetails(){if(!nodes[detailTarget])return;renderDetails();ensureLog()}
$('details').onclick=openDetails;$('close').onclick=$('close2').onclick=()=>$('modal').close();$('modal').addEventListener('click',e=>{if(e.target===$('modal')){const r=$('modal').getBoundingClientRect();if(e.clientX<r.left||e.clientX>r.right||e.clientY<r.top||e.clientY>r.bottom)$('modal').close()}const b=e.target.closest('.deplist button');if(b){select(+b.dataset.id,'graph');ensureVisible(nodes[selected]);openDetails()}});$('copyKey').onclick=async()=>{const n=nodes[detailTarget];if(!n)return;try{await navigator.clipboard.writeText(n.key);$('copyKey').textContent='Copied';setTimeout(()=>$('copyKey').textContent='Copy artifact key',1200)}catch(e){window.prompt('Copy artifact key',n.key)}};
for(const b of [$('tabBuild'),$('tabRebuild')])b.onclick=()=>setKind(b.dataset.kind,true);
function setKind(kind,load){logKind=kind;for(const b of [$('tabBuild'),$('tabRebuild')]){const on=b.dataset.kind===kind;b.classList.toggle('active',on);b.setAttribute('aria-selected',on)}$('logViewport').setAttribute('aria-label',kind==='build'?'Build log':'Rebuild log');if(load)ensureLog()}
window.addEventListener('keydown',e=>{if($('modal').open||['INPUT','SELECT','TEXTAREA'].includes(document.activeElement.tagName))return;const key=e.key;if(!['ArrowDown','ArrowUp','Enter','Escape'].includes(key))return;if(key==='Enter'&&document.activeElement.tagName==='BUTTON')return;e.preventDefault();if(key==='Escape'){clearSelection();return}if(key==='Enter'){openDetails();return}if(!navigation.length)return;let p=navigation.findIndex(r=>r.group===selectedGroup&&r.id===selected);p=p<0?0:Math.max(0,Math.min(navigation.length-1,p+(key==='ArrowDown'?1:-1)));const r=navigation[p];if(r.id<0)selectGroup(r.group,false);else select(r.id,'keyboard')});

// ---------------------------------------------------------------------------
// Logs: on-demand per target and phase, virtualized (bounded DOM rows),
// multiline-aware and scaled for logs beyond the browser's scroll height.
const LOG_ROW=18, LOG_PAD=8, LOG_BUFFER=24, LOG_MAX_SPACE=8e6, LOG_CACHE=3;
const logMetrics={};window.glbxLogMetrics=logMetrics;
const logCache=new Map(); // `${key}|${kind}|${digest}` -> parsed log
let cur=null, curState='', logReq=0, logSpace=null, logWindow=null, logFrame=0, logFirst=-1, logLast=-1;
const SGR={'30':'ansi-black','31':'ansi-red','32':'ansi-green','33':'ansi-yellow','34':'ansi-blue','35':'ansi-magenta','36':'ansi-cyan','37':'ansi-white','90':'ansi-gray','91':'ansi-red','92':'ansi-green','93':'ansi-yellow','94':'ansi-blue','95':'ansi-magenta','96':'ansi-cyan','97':'ansi-white'};
const CSI=/\x1b\[([0-9;?]*)([A-Za-z])/g;
// applySGR updates a {fg,bold,dim} style from one SGR parameter list.
function applySGR(st,params){for(const c of (params||'0').split(';')){if(c===''||c==='0'){st.fg='';st.bold=false;st.dim=false}else if(c==='39')st.fg='';else if(c==='1')st.bold=true;else if(c==='2')st.dim=true;else if(c==='22'){st.bold=false;st.dim=false}else if(SGR[c])st.fg=SGR[c]}}
const styleClass=st=>[st.fg,st.bold?'ansi-bold':'',st.dim?'ansi-dim':''].filter(Boolean).join(' ');
function appendLogMessage(el,msg,st){let m,last=0;function part(t){if(!t)return;const cls=styleClass(st);if(!cls)el.append(document.createTextNode(t));else{const span=document.createElement('span');span.className=cls;span.textContent=t;el.append(span)}}CSI.lastIndex=0;while((m=CSI.exec(msg))!==null){part(msg.slice(last,m.index));last=CSI.lastIndex;if(m[2]==='m')applySGR(st,m[1])}part(msg.slice(last))}
function logPrefix(r){return '['+String(r.level).toUpperCase()+'] '+r.component+': '}
function columnsOf(txt){if(txt.includes('\x1b'))txt=txt.replace(CSI,'');if(!txt.includes('\t'))return txt.length;let c=0;for(const ch of txt)c+=ch==='\t'?8-(c%8):1;return c}
// parseLog builds the visual-line index: one row per physical line, so that
// multiline records never overlap later rows.
function parseLog(raw){
  let p=performance.now();const records=JSON.parse(raw);if(!Array.isArray(records))throw new Error('unexpected log format');logMetrics.parseMs=Math.round(performance.now()-p);logMetrics.records=records.length;
  p=performance.now();let multi=0,maxColumns=0;
  for(const r of records){r.msg=String(r.msg??'');if(r.msg.includes('\n')||r.msg.includes('\r'))multi++}
  let recOf=null,subOf=null,count=records.length;const splits=new Map();
  if(multi){
    const ro=[],so=[];
    records.forEach((r,i)=>{if(!(r.msg.includes('\n')||r.msg.includes('\r'))){ro.push(i);so.push(0);return}const lines=r.msg.replace(/\r\n?/g,'\n').split('\n');splits.set(i,lines);for(let k=0;k<lines.length;k++){ro.push(i);so.push(k)}});
    recOf=Uint32Array.from(ro);subOf=Uint32Array.from(so);count=ro.length;
  }
  for(let i=0;i<records.length;i++){const r=records[i],pre=logPrefix(r).length,lines=splits.get(i);if(!lines){maxColumns=Math.max(maxColumns,pre+columnsOf(r.msg))}else for(const l of lines)maxColumns=Math.max(maxColumns,pre+columnsOf(l))}
  logMetrics.indexMs=Math.round(performance.now()-p);
  return {records,recOf,subOf,count,splits,starts:new Map(),maxColumns};
}
// lineAt returns [record, text, initial ANSI style, first line of record].
function lineAt(L,i){
  const ri=L.recOf?L.recOf[i]:i,sub=L.subOf?L.subOf[i]:0,r=L.records[ri],lines=L.splits.get(ri);
  if(!lines)return [r,r.msg,{fg:'',bold:false,dim:false},true];
  let starts=L.starts.get(ri);
  if(!starts){starts=[];const st={fg:'',bold:false,dim:false};for(const l of lines){starts.push({...st});let m;CSI.lastIndex=0;while((m=CSI.exec(l))!==null)if(m[2]==='m')applySGR(st,m[1])}L.starts.set(ri,starts)}
  return [r,lines[sub],{...starts[sub]},sub===0];
}
function logGeometry(v){const total=cur.count*LOG_ROW+2*LOG_PAD,scaled=total>LOG_MAX_SPACE;return {scaled,space:scaled?LOG_MAX_SPACE:total}}
function renderLogWindow(){
  const v=$('logViewport');if(!cur||!logWindow||!v.clientHeight)return;
  const t=performance.now(), count=cur.count, g=logGeometry(v);
  let first,last,top;
  if(!g.scaled){
    const visibleFirst=Math.min(count-1,Math.max(0,Math.floor((v.scrollTop-LOG_PAD)/LOG_ROW)));
    const visibleLast=Math.min(count,Math.ceil((v.scrollTop+v.clientHeight-LOG_PAD)/LOG_ROW));
    // Reuse the current window while the visible rows remain within its buffer.
    if(!(logFirst<0||visibleFirst<logFirst+Math.min(8,logFirst)||visibleLast>logLast-Math.min(8,count-logLast)))return metrics(t);
    first=Math.max(0,visibleFirst-LOG_BUFFER);last=Math.min(count,visibleLast+LOG_BUFFER);top=LOG_PAD+first*LOG_ROW;
    if(first===logFirst&&last===logLast)return metrics(t);
  }else{
    // Map the scroll position proportionally onto line indices.
    const rows=Math.max(1,(v.clientHeight-2*LOG_PAD)/LOG_ROW),maxScroll=Math.max(1,g.space-v.clientHeight),pos=Math.min(1,v.scrollTop/maxScroll)*Math.max(0,count-rows);
    const visibleFirst=Math.floor(pos);first=Math.max(0,visibleFirst-LOG_BUFFER);last=Math.min(count,Math.ceil(pos+rows)+LOG_BUFFER);
    top=v.scrollTop+LOG_PAD-(pos-first)*LOG_ROW;
  }
  const frag=document.createDocumentFragment();
  for(let i=first;i<last;i++){
    const [r,text,st,head]=lineAt(cur,i),el=document.createElement('div');
    el.className='logline '+(['info','debug','warn','error'].includes(r.level)?r.level:'info');
    el.dataset.line=i+1;el.textContent=head?logPrefix(r):' '.repeat(logPrefix(r).length);
    if(text.includes('\x1b')||st.fg||st.bold||st.dim)appendLogMessage(el,text,st);else el.append(document.createTextNode(text));
    frag.appendChild(el);
  }
  logWindow.style.top=top+'px';logWindow.replaceChildren(frag);logFirst=first;logLast=last;
  metrics(t);
}
function metrics(t){const ms=performance.now()-t;logMetrics.lastWindowMs=+ms.toFixed(2);logMetrics.maxWindowMs=Math.max(logMetrics.maxWindowMs||0,ms);logMetrics.renderedRows=logLast-logFirst}
function queueLogWindow(){if(!logFrame)logFrame=requestAnimationFrame(()=>{logFrame=0;renderLogWindow()})}
function notice(html,cls=''){const v=$('logViewport');cur=null;logWindow=null;logFirst=logLast=-1;v.scrollTop=0;v.scrollLeft=0;const d=document.createElement('div');d.className='lognotice'+(cls?' '+cls:'');d.innerHTML=html;v.replaceChildren(d);$('logTop').disabled=$('logEnd').disabled=true}
function logURL(n,kind){return `api/v1/runs/${encodeURIComponent(runId)}/logs/${kind}?target=${encodeURIComponent(n.key)}`}
// logSituation describes what the log view shows for the target and phase.
function logSituation(n,kind){
  const d=detailOf(n.id),phase=kind==='build'?0:1,word=kind==='build'?'build':'rebuild';
  if(n.status==='running'){const url=d&&d.job_url&&/^https:\/\//.test(d.job_url)?d.job_url:'';return {state:'running:'+url,html:'Logs will be available once the build is completed.'+(url?` Live logs can be viewed in the <a href="${esc(url)}" target="_blank" rel="noopener">GitHub Actions job output</a>.`:' Live logs can be viewed in the GitHub Actions job output.')}}
  if(n.status==='cached')return {state:'cached',html:'This artifact was already available from the cache; it was not built in this run.'};
  if(n.status==='pending')return {state:'pending',html:'This artifact has not been built yet.'};
  if(n.status==='blocked')return {state:'blocked',html:`This artifact was not built because a dependency ${d&&d.blocked_by?'(<span class="mono">'+esc(d.blocked_by)+'</span>) ':''}could not be built.`};
  const ref=d&&d.logs?d.logs[kind]:null;
  if(ref&&ref.digest)return {state:'log:'+ref.digest,ref};
  const ph=n.phases[phase];
  if(!d||!d.worker)return {state:'none',html:`No ${word} was executed${d&&d.reason?' ('+esc(d.reason)+')':''}.`};
  if(!ph||ph==='not-started')return {state:'notrun',html:`The ${word} did not run.`};
  return {state:'unavailable',html:`No ${word} log is available: it could not be published.`};
}
async function ensureLog(){
  const n=nodes[detailTarget];if(!n||!$('modal').open)return;
  const s=logSituation(n,logKind),state=n.key+'|'+logKind+'|'+s.state;
  if(state===curState){queueLogWindow();return}
  curState=state;const req=++logReq;
  $('logDownload').disabled=!s.ref;
  if(!s.ref){notice(s.html);return}
  const ck=n.key+'|'+logKind+'|'+s.ref.digest;
  let L=logCache.get(ck);
  if(!L){
    notice(`Loading ${logKind} log…`);
    try{
      const t=performance.now();
      const resp=await fetch(logURL(n,logKind));
      if(!resp.ok){let msg='';try{msg=(await resp.json()).error}catch(e){}throw new Error(msg||('HTTP '+resp.status))}
      let raw=await resp.text();logMetrics.fetchMs=Math.round(performance.now()-t);
      if(req!==logReq)return;
      await new Promise(r=>requestAnimationFrame(()=>setTimeout(r,0)));
      L=parseLog(raw);raw=null;
      logCache.set(ck,L);while(logCache.size>LOG_CACHE)logCache.delete(logCache.keys().next().value);
    }catch(err){if(req===logReq){logMetrics.error=String(err);notice('Log unavailable: '+esc(err.message||String(err)),'error');curState=''}return}
    if(req!==logReq)return;
  }else{logCache.delete(ck);logCache.set(ck,L)}
  showLog(L);
}
function showLog(L){
  const v=$('logViewport');
  if(!L.count){notice('The log is empty.');$('logDownload').disabled=false;return}
  cur=L;logFirst=logLast=-1;
  // Size the horizontal extent once (including tab stops), so it does not jump
  // when the window is recycled.
  const measure=document.createElement('canvas').getContext('2d');measure.font=getComputedStyle(v).font;const charWidth=measure.measureText('M').width;
  logSpace=document.createElement('div');logSpace.className='logspace';logSpace.style.height=logGeometry(v).space+'px';logSpace.style.width=Math.ceil(L.maxColumns*charWidth+24)+'px';
  logWindow=document.createElement('div');logWindow.className='logwindow';logSpace.appendChild(logWindow);v.replaceChildren(logSpace);v.scrollTop=0;v.scrollLeft=0;
  $('logTop').disabled=$('logEnd').disabled=false;
  logMetrics.scrollHeight=v.scrollHeight;logMetrics.lines=L.count;renderLogWindow();
}
$('logViewport').addEventListener('scroll',queueLogWindow,{passive:true});
new ResizeObserver(queueLogWindow).observe($('logViewport'));
$('logTop').onclick=()=>{$('logViewport').scrollTop=0;renderLogWindow()};
$('logEnd').onclick=()=>{$('logViewport').scrollTop=$('logViewport').scrollHeight;renderLogWindow()};
$('logDownload').onclick=()=>{const n=nodes[detailTarget];if(!n)return;const a=document.createElement('a');a.href=logURL(n,logKind);a.download=`${n.key.replace(/[^A-Za-z0-9._-]+/g,'_')}.${logKind}.log.json`;document.body.append(a);a.click();a.remove()};
$('modal').addEventListener('close',()=>{curState='';logReq++;if(!pendingKey)setHashTarget('')});

// ---------------------------------------------------------------------------
// Snapshot polling: about every two seconds while the run is active (and
// while no data exists yet), conditional on the ETag; stops once terminal.
let etag='', pollTimer=0, polling=false;
function schedule(ms){clearTimeout(pollTimer);pollTimer=setTimeout(poll,ms)}
async function poll(){
  if(polling)return;polling=true;
  try{
    const resp=await fetch(`api/v1/runs/${encodeURIComponent(runId)}`,{cache:'no-store',headers:etag?{'If-None-Match':etag}:{}});
    if(resp.status===200){const s=await resp.json();etag=resp.headers.get('ETag')||'';applySnapshot(s)}
    else if(resp.status===404&&!snap){$('placeholder').classList.add('show')}
  }catch(e){/* transient; keep polling */}
  finally{polling=false}
  if(!(snap&&snap.finished))schedule(document.hidden?10000:2000);
}
document.addEventListener('visibilitychange',()=>{if(!document.hidden&&runId&&!(snap&&snap.finished))schedule(0)});
window.addEventListener('hashchange',()=>{
  const {run,key}=parseHash();
  if(run!==runId){location.reload();return}
  if(!key){if($('modal').open)$('modal').close();return}
  if(!openKey(key)){pendingKey=snap&&snap.finished?'':key;if($('modal').open)$('modal').close()}
});

function start(){
  renderSummary();applyFilters();
  const h=parseHash();runId=h.run;pendingKey=h.key;
  if(!/^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/.test(runId)){runId='';$('placeholder').classList.add('show');return}
  poll();
}
start();
})();
