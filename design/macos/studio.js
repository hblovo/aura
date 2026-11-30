// 离线设计稿以固定会话呈现状态，所有交互仅在当前窗口内生效。
const icons = {
  edit: '<path d="M13 5H5v14h14v-8M10 14l1-4 7-7 3 3-7 7z"/>',
  search: '<circle cx="10.5" cy="10.5" r="6.5"/><path d="m16 16 5 5"/>',
  mac: '<rect x="3" y="4" width="18" height="13" rx="2"/><path d="M8 21h8m-4-4v4"/>',
  sidebar: '<rect x="3" y="4" width="18" height="16" rx="3"/><path d="M9 4v16"/>',
  folder: '<path d="M3 7V5h6l2 2h10v12H3z"/>',
  up: '<path d="M12 19V5m-6 6 6-6 6 6"/>',
  inspect:'<rect x="3" y="4" width="18" height="16" rx="3"/><path d="M15 4v16"/>',
  close:'<path d="m6 6 12 12M18 6 6 18"/>',
  chevron:'<path d="m7 10 5 5 5-5"/>',
  appearance:'<circle cx="12" cy="12" r="8.2"/><path fill="currentColor" stroke="none" d="M12 4a8 8 0 0 1 0 16z"/>',
  prompt:'<rect x="3" y="4.5" width="18" height="15" rx="3"/><path d="m6.5 9 3 3-3 3m6 0H17"/>',
  stop:'<rect x="6" y="6" width="12" height="12" rx="2" fill="currentColor" stroke="none"/>'
};
const $ = id => document.getElementById(id);
function icon(name) {
  return '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.55" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">'+icons[name]+'</svg>';
}
document.querySelectorAll('[data-icon]').forEach(el=>el.innerHTML=icon(el.dataset.icon));
const samples=[
  {title:'梳理 Aura 的项目结构',question:'帮我梳理一下 Aura 的项目结构，先从入口和核心模块看起。',answer:'我先查看工作区目录，再读取 go.mod，确认模块入口和依赖。',running:true,tools:[{name:'list_dir',args:'path: .',out:'cmd/    internal/    pkg/\nassets/    README.md    go.mod'},{name:'read_file',args:'path: go.mod',pending:true}]},
  {title:'理解会话的输入队列',question:'运行中发出的下一条消息会怎么处理？',answer:'普通消息会排队，等当前轮次结束再执行。选择「补充本轮」，Agent 会在下一次调用模型前读取补充内容。',tools:[]},
  {title:'本地服务启动方式',question:'怎么启动本机的 Aura 服务？',answer:'在项目目录执行 go run ./cmd/aura serve，然后打开终端输出的连接地址。',tools:[]},
  {title:'检查 Go 模块依赖',question:'解读 go.mod',answer:'模块路径是 github.com/hblovo/aura。服务端使用 github.com/coder/websocket 将会话事件发送给客户端。',tools:[{name:'read_file',args:'path: go.mod',out:'module github.com/hblovo/aura\n\ngo 1.27.4\n\nrequire github.com/coder/websocket v1.8.15 // indirect'}]}
];
let selected=null;
function make(tag,cls,value){
  const el=document.createElement(tag);if(cls)el.className=cls;if(value!==undefined)el.textContent=value;return el;
}
const narrowWindow = matchMedia('(max-width: 760px)');
const wideWindow = matchMedia('(min-width: 1150px)');
let sidebarVisible = !narrowWindow.matches;
let inspectorVisible = wideWindow.matches;
function layout() {
  $('rail').hidden = !sidebarVisible;
  $('sidebar').setAttribute('aria-expanded', String(sidebarVisible));
  $('dismissSidebar').hidden = !(sidebarVisible && narrowWindow.matches);
  $('inspector').hidden = !selected || !inspectorVisible;
  $('inspect').hidden = !selected;
  $('inspect').setAttribute('aria-expanded', String(!$('inspector').hidden));
}
narrowWindow.addEventListener('change', () => { sidebarVisible = !narrowWindow.matches; layout(); });
wideWindow.addEventListener('change', () => { inspectorVisible = wideWindow.matches; layout(); });
function history() {
  $('new').setAttribute('aria-current', selected ? 'false' : 'page');
  $('history').replaceChildren(...samples.map(s => {
    const b = make('button', 'hist');
    b.setAttribute('aria-current', s === selected ? 'page' : 'false');
    b.append(make('span', 'rowtitle', s.title));
    if (s.running) b.append(make('small', 'working', '正在读取 go.mod'));
    b.onclick = () => openChat(s);
    return b;
  }));
}
function updateSend() {
  $('composer').querySelector('.send').disabled = !$('ask').value.trim();
}
function home() {
  selected = null;
  $('conversation').hidden = true;
  $('home').hidden = false;
  $('crumb').textContent = '新对话';
  $('mode').hidden = $('stop').hidden = true;
  $('ideas').hidden = false;
  $('ask').value = '';
  $('ask').placeholder = '发消息…';
  history();
  layout();
  updateSend();
}
function showTools(){
  const tools=selected.tools;
  $('count').textContent=tools.length+' 次调用';$('tools').replaceChildren();$('nodes').replaceChildren();
  $('orbitplot').hidden=!tools.length;
  if(!tools.length)$('tools').append(make('p','activity','此轮没有工具调用'));
  tools.forEach((t,i)=>{
    const row=make('details','toolrow');row.open=i===0;
    const name=make('summary');name.append(make('code','',t.name),make('small','',t.pending?'读取中':t.stopped?'已中断':'已完成'));
    const body=make('pre','',t.args+(t.out?'\n\n'+t.out:''));
    row.append(name,body);$('tools').append(row);
    const n=make('button','node'+(t.pending?' pending':'')+(row.open?' selected':''));
    n.title=t.name;n.setAttribute('aria-label','查看 '+t.name);n.onclick=()=>row.open=!row.open;
    row.ontoggle=()=>n.classList.toggle('selected',row.open);$('nodes').append(n);
  });
}
function displayMessage(type,text){
  const item=make('div','message');
  if(type==='user'){item.append(make('div','usertext',text));}
  else if(type==='note'){item.append(make('div','activity',text));}
  else{
    const by=make('div','by');const logo=make('img');logo.src='../../assets/logo.svg';logo.alt='';
    by.append(logo,document.createTextNode('Aura'));item.append(by,make('p','',text));
  }
  $('timeline').append(item);
}
function openChat(s) {
  selected = s;
  $('home').hidden = true;
  $('conversation').hidden = false;
  $('crumb').textContent = s.title;
  $('timeline').replaceChildren();
  displayMessage('user', s.question);
  if (s.answer) displayMessage('assistant', s.answer);
  if (s.running && s.tools.length) displayMessage('note', '正在读取 go.mod');
  for (const [role, text] of s.extra || []) displayMessage(role, text);
  $('stop').hidden = $('mode').hidden = !s.running;
  $('ideas').hidden = true;
  $('ask').placeholder = s.running ? '补充本轮任务…' : '继续对话…';
  $('ask').value = '';
  if (narrowWindow.matches) sidebarVisible = false;
  showTools();
  history();
  layout();
  updateSend();
}
function stop(){
  if(!selected.running)return;
  selected.running=false;selected.tools.filter(t=>t.pending).forEach(t=>{t.pending=false;t.stopped=true;});
  (selected.extra??=[]).push(['note','本轮已停止。']);openChat(selected);
}
const examples = new Map([
  ['梳理项目结构', samples[0]],
  ['解读 go.mod', samples[3]],
  ['了解如何启动服务', samples[2]]
]);
$('composer').onsubmit = event => {
  event.preventDefault();
  const text = $('ask').value.trim();
  if (!text) return;
  if (!selected) {
    const example = examples.get(text);
    if (example) { openChat(example); return; }
    const s = {title:text, question:text, tools:[], extra:[['note','设计预览 · 消息仅保存在此窗口。']]};
    samples.unshift(s);
    openChat(s);
    return;
  }
  const running = selected.running;
  const mode = $('mode').value;
  if (running && mode === 'interrupt') stop();
  const status = {queue:'已排入下一轮', steer:'已提交本轮补充', interrupt:'已置于队首'};
  (selected.extra ??= []).push(['user', text], ['note', running ? status[mode] : '设计预览 · 已添加消息']);
  openChat(selected);
  $('conversation').scrollTop = $('conversation').scrollHeight;
};
$('ask').oninput = updateSend;
$('ask').onkeydown = e => {
  if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && e.keyCode !== 229) {
    e.preventDefault();
    $('composer').requestSubmit();
  }
};
document.querySelectorAll('[data-prompt]').forEach(button => {
  button.onclick = () => {
    $('ask').value = button.dataset.prompt;
    $('examples').hidePopover();
    $('ask').focus();
    updateSend();
  };
});
$('ideas').onclick = () => {
  const rect = $('ideas').getBoundingClientRect();
  $('examples').style.left = rect.left + 'px';
  $('examples').style.bottom = (innerHeight - rect.top + 6) + 'px';
};
$('new').onclick = () => {
  if (narrowWindow.matches) sidebarVisible = false;
  home();
  $('ask').focus();
};
$('stop').onclick = stop;
$('project').onclick = () => {
  $('history').hidden = !$('history').hidden;
  $('project').setAttribute('aria-expanded', String(!$('history').hidden));
};
$('sidebar').onclick = () => { sidebarVisible = !sidebarVisible; layout(); };
$('dismissSidebar').onclick = () => { sidebarVisible = false; layout(); };
$('inspect').onclick = () => { inspectorVisible = !inspectorVisible; layout(); };
$('closeInspector').onclick = () => { inspectorVisible = false; layout(); $('inspect').focus(); };
function matches(){
  const items=samples.filter(s=>s.title.toLowerCase().includes($('filter').value.trim().toLowerCase()));
  $('matches').replaceChildren(...items.map(s=>{const b=make('button','',s.title);b.onclick=()=>{$('dialog').close();openChat(s);};return b;}));
  if(!items.length)$('matches').append(make('p','','没有匹配的对话'));
}
$('find').onclick=()=>{$('filter').value='';matches();$('dialog').showModal();$('filter').focus();};
$('filter').oninput=matches;
document.addEventListener('keydown',e=>{
  if(!(e.metaKey||e.ctrlKey))return;
  if(e.key==='k'||e.key==='n'){e.preventDefault();if($('dialog').open)$('dialog').close();$(e.key==='k'?'find':'new').click();}
});
if(location.hash==='#conversation')openChat(samples[0]);else home();
