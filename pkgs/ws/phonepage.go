package main

import (
	"html"
	"html/template"
	"regexp"
	"strings"
)

// The look of the phone pages (serve.go): the list as cards, a row's page
// with what its session says and shows, and a bar at the bottom to answer
// it. Pages keep themselves current by fetching themselves and swapping in
// the parts that changed, so reading is never interrupted.

const phoneCSS = `
:root{--bg:#1d2021;--card:#282828;--line:#3c3836;--fg:#ebdbb2;--dim:#928374;--red:#fb4934;--yellow:#fabd2f;--green:#b8bb26;--blue:#83a598;--purple:#d3869b}
*{box-sizing:border-box}
html{-webkit-text-size-adjust:100%;overscroll-behavior-y:contain}
#pull{height:0;overflow:hidden;text-align:center;color:var(--dim,#888);font-size:13px;line-height:40px;transition:height .12s ease-out}
body{font:16px/1.4 -apple-system,system-ui,sans-serif;margin:0;background:var(--bg);color:var(--fg);padding-bottom:env(safe-area-inset-bottom)}
a{color:inherit;text-decoration:none}
nav{display:flex;overflow-x:auto;background:var(--card);position:sticky;top:0;z-index:3;padding-top:env(safe-area-inset-top);scrollbar-width:none;border-bottom:1px solid var(--line)}
nav::-webkit-scrollbar{display:none}
nav a{padding:.75em .9em;white-space:nowrap;color:var(--dim);font-weight:500}
nav a.on{color:var(--fg);box-shadow:inset 0 -3px var(--yellow)}
.r{color:var(--red)}.y{color:var(--yellow)}.g{color:var(--green)}.b{color:var(--blue)}.m{color:var(--purple)}.d{color:var(--dim)}.B{font-weight:700}
.note{background:var(--green);color:#1d2021;font-weight:600;padding:.8em 1em;position:sticky;top:2.9em;z-index:2}
.note.bad{background:var(--red)}
#list{padding:.5em .6em 2em}
.proj~#list{padding-bottom:6em}.proj{padding:.8em .9em 0}.proj h1{font-size:1.25em;margin:.3em 0 .2em;word-break:break-word}.proj p{margin:.2em 0 .5em}
.head{color:var(--dim);font-size:.8em;font-weight:700;letter-spacing:.06em;margin:1.2em .3em .4em;text-transform:uppercase}
.info{color:var(--dim);font-size:.85em;margin:.3em .3em;white-space:pre-wrap;word-break:break-word}
.mono{font:12px ui-monospace,Menlo,monospace;white-space:pre-wrap;word-break:break-word;padding:.15em .4em}
.card{display:block;background:var(--card);border-radius:12px;padding:.7em .8em;margin:.45em 0;border-left:4px solid var(--line)}
.card.in{margin-left:1.2em}
.card.act{border-left-color:var(--red)}.card.turn{border-left-color:var(--yellow)}.card.yours{border-left-color:var(--purple)}
.card.working{border-left-color:var(--green)}.card.waiting{border-left-color:var(--blue)}.card.quiet{opacity:.6}
.card .top{display:flex;justify-content:space-between;gap:.6em;align-items:baseline}
.card .name{font-weight:600;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.card .age{color:var(--dim);font-size:.85em;white-space:nowrap}
.pills{margin:.3em 0 0;display:flex;flex-wrap:wrap;gap:.3em}
.pill{font-size:.78em;padding:.12em .55em;border-radius:99px;background:var(--line);white-space:nowrap;max-width:100%;overflow:hidden;text-overflow:ellipsis}
.pill.r{background:#4a2420}.pill.y{background:#4a3f1a}.pill.g{background:#343a17}.pill.b{background:#25353a}.pill.m{background:#40283a}
.why{color:#bdae93;font-size:.9em;margin-top:.35em;display:-webkit-box;-webkit-line-clamp:3;-webkit-box-orient:vertical;overflow:hidden}
main{padding:.8em .8em 9em}
h1{font-size:1.25em;margin:.1em 0 .3em;word-break:break-word}
.sec{color:var(--dim);font-size:.8em;font-weight:700;letter-spacing:.06em;text-transform:uppercase;margin:1.4em 0 .4em}
.box{background:var(--card);border-radius:12px;padding:.8em}
.kv{display:grid;grid-template-columns:auto 1fr;gap:.3em .8em;font-size:.92em}
.kv dt{color:var(--dim)}.kv dd{margin:0;word-break:break-word}
.msg{white-space:pre-wrap;word-break:break-word;font-size:.97em}
.msg code{font:.88em ui-monospace,Menlo,monospace;background:var(--line);padding:.05em .3em;border-radius:4px}
.said{font:11px/1.3 ui-monospace,Menlo,monospace;white-space:pre-wrap;overflow-wrap:anywhere;overflow:auto;max-height:70vh}
.term{font:10px/1.25 ui-monospace,Menlo,monospace;white-space:pre;overflow:auto;max-height:62vh;max-height:min(62vh,calc(100dvh - 14em));-webkit-overflow-scrolling:touch}
#paused{margin:.4em 0;color:var(--dim);font-size:.9em}
#paused button{margin-left:.5em}
.chips{display:flex;flex-wrap:wrap;gap:.4em;margin-top:.8em}
form{display:contents}
button{font:inherit;padding:.55em .95em;border:0;border-radius:99px;background:var(--line);color:var(--fg);font-weight:500}
button.go{background:var(--green);color:#1d2021;font-weight:700}
button:disabled{opacity:.5}
.bar{position:fixed;left:0;right:0;bottom:0;background:var(--card);border-top:1px solid var(--line);padding:.6em .7em calc(.6em + env(safe-area-inset-bottom));z-index:3}
.bar .row{display:flex;gap:.5em;align-items:flex-end}
.bar textarea{flex:1;min-height:2.6em;max-height:45vh;overflow-y:auto;font:inherit;background:var(--bg);color:inherit;border:1px solid var(--line);border-radius:18px;padding:.55em .8em;resize:none}
.bar textarea:focus{min-height:7.5em}
.bar .keys{display:flex;flex-wrap:wrap;gap:.4em}
.bar .hint{color:var(--dim);font-size:.8em;margin-bottom:.4em}
.fresh{color:var(--dim);font-size:.75em;margin-top:1.5em;text-align:center}
body{touch-action:pan-y;overflow-x:hidden}
@keyframes inR{from{transform:translateX(6vw);opacity:0}to{transform:none;opacity:1}}
@keyframes inL{from{transform:translateX(-6vw);opacity:0}to{transform:none;opacity:1}}
[data-slide=right] #list,[data-slide=right] main{animation:inR .12s ease-out both}
[data-slide=left] #list,[data-slide=left] main{animation:inL .12s ease-out both}
.term{touch-action:pan-x pan-y;-webkit-text-size-adjust:none;text-size-adjust:none;font-size:var(--fit,10px)}
#fit{margin:.4em 0;font-size:.85em;padding:.4em .8em}
`

// phoneJS runs on every page: it keeps the parts of the page named in
// data-live current without reloading it, shows that a tapped button was
// taken, and goes where a tapped notification asked to go.
const phoneJS = `
var wsBusy=0; // buttons whose action has not come back yet
// A session's screen comes with what scrolled off above it, and starts at
// its end, where the session is now. It follows what is new until the user
// scrolls up in it to read: then it stays as it is, and says so, until it
// is scrolled back down or sent back to its end.
var wsFollow=true;
function wsTerm(){return document.querySelector('.term');}
function wsAtEnd(t){return t.scrollHeight-t.scrollTop-t.clientHeight<24;}
function wsPaused(){var p=document.getElementById('paused');if(p)p.hidden=wsFollow||!wsTerm();}
// Fit to width: the text is made as small as its longest line needs to
// fit the box, so that a wide screen is read without scrolling sideways.
// Kept for the next visit.
var wsFit=false;try{wsFit=localStorage.getItem('wsFit')==='1';}catch(e){}
// The size is kept on the block around the screen, not on the screen
// itself, which a refresh replaces and compares. A reader further up
// stays at the same share of the way down.
function wsFitApply(){
  var t=wsTerm(),b=document.getElementById('fit'),s=document.getElementById('scr');
  if(b){b.hidden=!t;b.textContent=wsFit?'Full size text':'Fit to width';}
  if(!t||!s)return;
  var follow=wsFollow,share=t.scrollHeight>0?t.scrollTop/t.scrollHeight:0;
  if(!wsFit&&!s.style.getPropertyValue('--fit'))return;
  s.style.removeProperty('--fit');
  if(wsFit){
    var cs=getComputedStyle(t),pad=(parseFloat(cs.paddingLeft)||0)+(parseFloat(cs.paddingRight)||0);
    var w=t.clientWidth-pad,n=t.scrollWidth-pad;
    if(w>0&&n>w)s.style.setProperty('--fit',Math.max(4,Math.floor(parseFloat(cs.fontSize)*w/n*10)/10)+'px');
  }
  if(!follow){t.scrollTop=share*t.scrollHeight;wsFollow=false;wsPaused();}
}
function wsFitToggle(){wsFit=!wsFit;try{localStorage.setItem('wsFit',wsFit?'1':'0');}catch(e){}wsFitApply();if(wsFollow)wsToEnd();}
function wsToEnd(){wsFollow=true;wsFitApply();var t=wsTerm();if(t)t.scrollTop=t.scrollHeight;wsPaused();}
document.addEventListener('DOMContentLoaded',wsToEnd);
// Scrolling does not bubble: caught on its way down.
document.addEventListener('scroll',function(e){
  var t=e.target;if(!t.classList||!t.classList.contains('term'))return;
  wsFollow=wsAtEnd(t);wsPaused();
},true);
// The box is a share of the window's height: turned or resized, one that
// was at its end is put there again.
window.addEventListener('resize',function(){if(wsFollow)wsToEnd();else wsFitApply();});
function wsTyping(){var t=document.querySelector('textarea');return t&&(t.value!==''||document.activeElement===t);}
// A message box grows with what is typed in it, up to about half the
// screen, and is a few lines tall while it is being typed in.
function wsGrow(t){if(!t||t.tagName!=='TEXTAREA')return;t.style.height='auto';if(t.value!=='')t.style.height=(t.scrollHeight+2)+'px';}
document.addEventListener('input',function(e){wsGrow(e.target);});
document.addEventListener('focusin',function(e){wsGrow(e.target);});
function wsLive(url,ms){
  var flying=false,asked=0,shown=0;
  // force: after a button, when a look already under way would be of before it.
  window.wsNow=function(force){
    if(document.hidden||(flying&&!force))return;
    var mine=++asked;flying=true;
    fetch(url,{credentials:'same-origin'}).then(function(r){return r.ok?r.text():null;}).then(function(t){
      // An answer older than the one shown is of an earlier moment.
      if(!t||mine<shown)return;
      shown=mine;
      var d=new DOMParser().parseFromString(t,'text/html');
      var live=[].slice.call(document.querySelectorAll('[data-live]'));
      if(live.length&&!live.some(function(a){return d.getElementById(a.id);})){
        // The row has left the list: say so, and stop showing it as live.
        if(!wsLive.gone){wsLive.gone=true;wsToast('This row has left the list. Swipe right to go back.',true);}
        return;
      }
      live.forEach(function(a){
        // The screen, while it is being read further up, stays as it is.
        if(a.id==='scr'&&!wsFollow)return;
        var b=d.getElementById(a.id);
        if(!b||a.innerHTML===b.innerHTML)return;
        // Not under a message being typed, nor under a button still at work.
        if(a.dataset.live==='idle'&&(wsTyping()||wsBusy>0))return;
        a.innerHTML=b.innerHTML;
        if(a.id==='scr')wsToEnd();
      });
    }).catch(function(){}).then(function(){if(mine===asked)flying=false;});
  };
  setInterval(function(){wsNow();},ms);
}
function wsToast(text,bad){
  var n=document.querySelector('.note');
  if(!n){n=document.createElement('div');document.querySelector('nav').after(n);}
  n.className='note'+(bad?' bad':'');n.textContent=text;
  clearTimeout(wsToast.t);if(!bad)wsToast.t=setTimeout(function(){n.remove();},6000);
}
// A button acts without leaving the page, which stays where it was read
// to: it says "Sending…" at once, then what happened, and the page's live
// parts are brought up to date straight away.
document.addEventListener('submit',function(e){
  var f=e.target;if(f.getAttribute('action')!=='/do')return;
  // Asked first and refused (a form with its own question): nothing is sent.
  if(e.defaultPrevented)return;
  e.preventDefault();
  var bs=[].slice.call(f.querySelectorAll('button')),was=bs.map(function(b){return b.textContent;});
  bs.forEach(function(b){b.disabled=true;b.textContent='Sending…';});
  wsBusy++;
  fetch('/do',{method:'POST',credentials:'same-origin',headers:{'X-WS':'1'},body:new URLSearchParams(new FormData(f))})
    .then(function(r){
      // A refusal comes as plain words, not as data.
      if(!r.ok)return r.text().then(function(t){return {note:(t||'Refused ('+r.status+')').trim(),bad:true};});
      return r.json();})
    .then(function(d){
      if(d.back&&d.back!==location.pathname+location.search&&!d.bad){location.assign(d.back);return;}
      wsToast(d.note,d.bad);
      if(d.reload){setTimeout(function(){location.reload();},d.reload*1000);}
      var t=f.querySelector('textarea');if(t&&!d.bad){t.value='';t.blur();wsGrow(t);}
    })
    .catch(function(){wsToast('Did not reach the computer.',true);})
    .then(function(){
      wsBusy--;
      bs.forEach(function(b,i){if(b.isConnected){b.disabled=false;b.textContent=was[i];}});
      // What the action did shows at once, wherever the screen was read to.
      wsToEnd();
      if(window.wsNow)wsNow(true);
    });
});
// The note of the last action goes away by itself, and from the address.
(function(){var n=document.querySelector('.note');if(!n)return;
  history.replaceState(null,'',location.href.replace(/[?&]note=[^&]*/,''));
  if(!n.classList.contains('bad'))setTimeout(function(){n.remove();},6000);})();
// A swipe left or right goes to the next or the previous tab. On a row's
// page, which is no tab, a swipe right goes back to where it was opened
// from. Not from inside something that scrolls sideways itself, or while
// typing.
// The page follows the finger, slides away when let go far enough, and the
// next one slides in from the side it came from; let go early, or with no
// tab that way, and it springs back.
(function(){
  var page=document.querySelector('#list, main');if(!page)return;
  var tabs=[].slice.call(document.querySelectorAll('nav a')),at=tabs.findIndex(function(a){return a.classList.contains('on');});
  function target(dx){ // where a swipe that way leads, or nothing
    if(at<0)return dx>0?'back':null;
    var to=tabs[at+(dx<0?1:-1)];return to?to.getAttribute('href'):null;
  }
  var x0,y0,ok=false,side=false,dx=0;
  document.addEventListener('touchstart',function(e){
    var t=e.target;ok=e.touches.length===1&&!(t.closest&&t.closest('.term,nav,textarea,.bar'));
    side=false;dx=0;x0=e.touches[0].clientX;y0=e.touches[0].clientY;},{passive:true});
  document.addEventListener('touchmove',function(e){
    if(!ok)return;
    dx=e.touches[0].clientX-x0;var dy=e.touches[0].clientY-y0;
    if(!side){
      if(Math.abs(dy)>12&&Math.abs(dy)>Math.abs(dx)){ok=false;return;} // a scroll
      if(Math.abs(dx)<12||Math.abs(dx)<1.5*Math.abs(dy))return;
      side=true;page.style.transition='none';
    }
    // Against an edge with nothing beyond, it gives only a little.
    page.style.transform='translateX('+(target(dx)?dx:dx/4)+'px)';
    page.style.opacity=String(Math.max(.35,1-Math.abs(dx)/500));
  },{passive:true});
  function end(){
    if(!ok||!side){ok=false;return;}
    ok=false;
    var to=target(dx),far=Math.abs(dx)>55;
    page.style.transition='transform .12s ease-out, opacity .12s ease-out';
    if(!to||!far){page.style.transform='';page.style.opacity='';return;}
    // It fades out where the finger left it, drifting on a little: thrown
    // across the screen while the next page arrives, it looked like a jolt.
    page.style.transform='translateX('+(dx+(dx<0?-40:40))+'px)';page.style.opacity='0';
    sessionStorage.setItem('ws-in',dx<0?'right':'left');
    // At once: the page slides away while the next one is being fetched.
    if(to==='back'){history.length>1?history.back():location.assign('/');}else{location.assign(to);}
  }
  document.addEventListener('touchend',end,{passive:true});
  document.addEventListener('touchcancel',end,{passive:true});
  // Come back to by the back gesture, a page is shown as it was, not slid away.
  window.addEventListener('pageshow',function(e){if(e.persisted){page.style.transition='none';page.style.transform='';page.style.opacity='';}});
})();
// Pulled down from its top, the list asks GitHub again and shows what it
// then has: the list keeps itself current, but GitHub is read once a minute.
(function(){
  var list=document.getElementById('list'),pull=document.getElementById('pull');if(!list||!pull)return;
  var y0=0,x0=0,on=false,dy=0,busy=false,far=70;
  function show(h,text){pull.style.height=h+'px';pull.textContent=text;}
  document.addEventListener('touchstart',function(e){
    on=!busy&&e.touches.length===1&&window.scrollY<=0&&!(e.target.closest&&e.target.closest('nav,.bar,textarea'));
    dy=0;y0=e.touches[0].clientY;x0=e.touches[0].clientX;},{passive:true});
  document.addEventListener('touchmove',function(e){
    if(!on)return;
    dy=e.touches[0].clientY-y0;var dx=e.touches[0].clientX-x0;
    if(dy<=0||window.scrollY>0||Math.abs(dx)>Math.abs(dy)){on=false;show(0,'');return;}
    if(dy>12)show(Math.min(64,dy/2),dy>far?'Let go to refresh':'Pull to refresh');
  },{passive:true});
  function end(){
    if(!on){return;}
    on=false;
    if(dy<=far){show(0,'');return;}
    busy=true;show(40,'Asking GitHub…');
    fetch('/do',{method:'POST',credentials:'same-origin',headers:{'X-WS':'1'},body:new URLSearchParams({token:pull.dataset.token,a:'refresh'})})
      .then(function(r){return r.ok?r.json():r.text().then(function(t){return {note:(t||'Refused').trim(),bad:true};});})
      .then(function(d){if(d.bad)wsToast(d.note,true);if(window.wsNow)wsNow(true);})
      .catch(function(){wsToast('Could not reach ws.',true);})
      .then(function(){busy=false;show(0,'');});
  }
  document.addEventListener('touchend',end,{passive:true});
  document.addEventListener('touchcancel',function(){on=false;if(!busy)show(0,'');},{passive:true});
})();
// A tapped notification says which page it wants: the worker tells an open
// page directly, and leaves a note for one that is only now opening.
function wsGo(u){if(u&&location.pathname+location.search!==u)location.replace(u);}
function wsPending(){if(!('caches' in window))return;
  caches.open('ws-nav').then(function(c){return c.match('/pending').then(function(r){
    if(!r)return;return r.text().then(function(u){return c.delete('/pending').then(function(){wsGo(u);});});});}).catch(function(){});}
if('serviceWorker' in navigator){
  navigator.serviceWorker.addEventListener('message',function(e){if(e.data&&e.data.url)wsPending();});
}
wsPending();
document.addEventListener('visibilitychange',function(){if(!document.hidden)wsPending();});
`

var phonePage = template.Must(template.New("page").Parse(`<!doctype html><html{{if .Class}} class="{{.Class}}"{{end}}><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<meta name="theme-color" content="{{.ThemeColor}}"><meta name="apple-mobile-web-app-capable" content="yes">
<meta name="apple-mobile-web-app-status-bar-style" content="black-translucent">
<link rel="manifest" href="/manifest.json">
<title>{{.Title}}</title><style>{{.CSS}}</style></head><body>
<nav>{{range .Tabs}}<a href="{{.Href}}"{{if .On}} class="on"{{end}}>{{.Name}}</a>{{end}}</nav>
<script>
// Before anything is drawn: the tab bar is put where the tab in use is in
// sight, and the page takes the side it slides in from. Done later, both
// would show as a jump.
(function(){var n=document.querySelector('nav'),a=n.querySelector('a.on');
  if(a)n.scrollLeft=a.offsetLeft-(n.clientWidth-a.offsetWidth)/2;
  var f=sessionStorage.getItem('ws-in');sessionStorage.removeItem('ws-in');
  if(f)document.documentElement.dataset.slide=f;})();
</script>
{{if .Note}}<div class="note{{if .Bad}} bad{{end}}">{{.Note}}</div>{{end}}
{{if .PushKey}}<div id="push" hidden style="padding:.8em .8em 0"><button class="go" onclick="wsPush()">Turn on notifications</button> <span class="d" id="pushwhy"></span></div>{{end}}
{{with .Project}}<div class="proj"><a class="d" href="/?v=projects">‹ Projects</a>
<h1>{{.Name}}</h1>{{if .Goal}}<p>{{.Goal}}</p>{{end}}
<div class="pills">{{range .Segs}}<span class="pill {{.Class}}">{{.Text}}</span>{{end}}</div>
{{if not .Manager}}<p class="d">{{if .Key}}Its manager is not at its prompt: open it under Manager below.{{else}}Its manager has no session. Start it at the desk, or ask Control.{{end}}</p>{{end}}</div>{{end}}
{{with .Intake}}<main>
<p class="d">What came in and is not dealt with yet. Control turns an item into a project, a task or a reminder.</p>
<form method="post" action="/do"><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="a" value="intake-add">
<div class="bar" style="position:static;padding:0"><div class="row"><textarea name="text" rows="2" placeholder="Something that came in"></textarea><button class="go">Add</button></div></div></form>
{{range .Items}}<div class="card"><div class="top"><span class="name">{{.Name}}{{if .From}} <span class="d">{{.From}}</span>{{end}}</span><span class="age">{{.Age}}</span></div>
<div class="why" style="white-space:pre-wrap">{{.Text}}</div>{{if .URL}}<div class="why"><a href="{{.URL}}" rel="noreferrer">{{.URL}}</a></div>{{end}}
<div class="chips"><form method="post" action="/do"><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="k" value="{{.N}}"><input type="hidden" name="a" value="intake-give"><button class="go">Hand to Control</button></form>
<form method="post" action="/do"><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="k" value="{{.N}}"><input type="hidden" name="a" value="intake-done"><button>Done</button></form></div></div>
{{else}}<p class="d">Nothing waiting.</p>{{end}}
</main>{{end}}
{{if .IsList}}<div id="pull" data-token="{{.Token}}"></div><div id="list" data-live="always">
{{range .Lines}}{{if .Card}}<a class="card {{.Level}}{{if .Indent}} in{{end}}" href="{{.Href}}"><div class="top"><span class="name">{{.Name}}</span><span class="age">{{.Age}}</span></div>
<div class="pills">{{range .Segs}}<span class="pill {{.Class}}">{{.Text}}</span>{{end}}</div>{{if .Why}}<div class="why">{{.Why}}</div>{{end}}</a>
{{else if .Head}}<div class="head">{{.HTML}}</div>
{{else if .Mono}}<div class="mono">{{.HTML}}</div>
{{else}}<div class="info">{{.HTML}}</div>{{end}}{{end}}
</div>{{end}}
{{if .Accounts}}<main id="accs" data-live="idle"><div class="hint">Every session shares the live login. Switch it to:</div><div class="chips">{{range .Accounts}}<form method="post" action="/do" onsubmit="return confirm(this.dataset.q)" data-q="Make {{.}} the live login for every session?"><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="a" value="account"><input type="hidden" name="name" value="{{.}}"><button class="go">Use {{.}}</button></form>{{end}}</div></main>{{end}}
{{if .Zoo}}<pre id="zoo" class="mono" aria-hidden="true" style="white-space:pre;overflow:hidden;color:var(--dim);margin:0 .6em">{{.ZooStill}}</pre>
<script>(function(){var f={{.Zoo}},i=0,z=document.getElementById('zoo');if(!z||!f.length||matchMedia('(prefers-reduced-motion: reduce)').matches)return;setInterval(function(){i=(i+1)%f.length;z.textContent=f[i];},70);})();</script>{{end}}
{{if .More}}<main>{{range .More}}<a class="card" href="{{.Href}}"><div class="top"><span class="name">{{.Name}}</span></div></a>{{end}}</main>{{end}}
{{with .Project}}{{if .Manager}}<div class="bar" id="bar" data-live="idle"><form method="post" action="/do"><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="k" value="{{.Key}}"><input type="hidden" name="a" value="send">
<div class="row"><textarea name="text" rows="1" placeholder="Message the manager of {{.Name}}"></textarea><button class="go">Send</button></div></form></div>{{end}}{{end}}
{{if .StartControl}}<main><h1>Control</h1>
<p class="d">The control Claude is not running. It sees every session and helps you decide what to do next.</p>
<div class="chips"><form method="post" action="/do"><input type="hidden" name="token" value="{{.Token}}"><input type="hidden" name="k" value="{{.Control}}"><input type="hidden" name="a" value="control"><button class="go">Start the control Claude</button></form></div>
</main>{{end}}
{{with .Act}}<main>
<h1>{{$.Title}}</h1>
<p class="d">For {{.For}}</p>
<p class="d">{{if eq .What "push"}}What is ready to commit and push. Nothing is sent until you press its button and confirm.{{else if eq .What "agree"}}The design of this project, its waves, and what a second reader said of it. Its build starts only when you press the button and confirm.{{else}}What is staged to post. Each is posted only when you press its button and confirm, as you.{{end}}</p>
{{if .Stale}}<div class="note bad">That is no longer what is on offer: nothing was sent. Look again below.</div>{{end}}
{{if .Result}}<div class="sec">What that did</div><div class="box said">{{.Result}}</div>{{end}}
{{range .Items}}<div class="box said">{{.Text}}</div>
<div class="chips">{{$id := .ID}}{{range .Choices}}<form method="post" action="/act"{{if ne .A "d"}} onsubmit="return confirm(this.dataset.q)" data-q="{{.Label}}?"{{end}}><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="k" value="{{$.Act.Key}}"><input type="hidden" name="id" value="{{$id}}"><input type="hidden" name="ans" value="{{.A}}"><button>{{.Label}}</button></form>{{end}}</div>
{{end}}
{{if .Rest}}<div class="box said">{{.Rest}}</div>{{end}}
{{if not .Items}}<p class="d">Nothing here is waiting for your yes.</p>{{end}}
<div class="chips"><a href="/row?k={{.Key}}"><button type="button">Back to its page</button></a></div>
</main>{{end}}
{{with .Row}}<main>
<div id="head" data-live="always">
<h1>{{.Name}}</h1>
<div class="pills">{{if .Step}}<span class="pill {{if .AtDesk}}d{{else}}y{{end}}">{{.Step}}</span>{{end}}{{range .Segs}}<span class="pill {{.Class}}">{{.Text}}</span>{{end}}</div>
{{if .StepNote}}<p class="d">{{.StepNote}}</p>{{end}}
{{if .ActHref}}<div class="chips"><a href="{{.ActHref}}"><button type="button">{{.ActLabel}}</button></a></div>{{end}}
{{if .TaskNote}}<p class="d">{{.TaskNote}}</p>{{end}}
{{if .Fields}}<div class="sec">Where it stands</div><dl class="box kv">{{range .Fields}}<dt>{{.K}}</dt><dd>{{.V}}</dd>{{end}}</dl>{{end}}
{{if .Link}}<div class="chips"><a href="{{.Link}}"><button type="button">Open on GitHub</button></a></div>{{end}}
{{if .Tasks}}<div class="sec">Its tasks</div>{{range .Tasks}}<a class="card {{.Level}}" href="{{.Href}}"><div class="top"><span class="name">{{.Name}}</span><span class="age">{{.Age}}</span></div>
<div class="pills">{{range .Segs}}<span class="pill {{.Class}}">{{.Text}}</span>{{end}}</div>{{if .Why}}<div class="why">{{.Why}}</div>{{end}}</a>{{end}}{{end}}
</div>
<div id="out" data-live="always">
{{if .Brief}}<div class="sec">Brief</div><div class="box msg">{{.Brief}}</div>{{end}}
{{if .Last}}<div class="sec">Claude's last message</div><div class="box msg">{{.LastHTML}}</div>{{end}}
</div>
<div id="scr" data-live="always">
{{if .Screen}}<div class="sec">Its screen now <span class="d">(scroll up for what came before)</span></div><div class="box term">{{.Screen}}</div>{{end}}
</div>
<button type="button" id="fit" hidden onclick="wsFitToggle()">Fit to width</button>
<div id="paused" hidden>Not following while you read further up.<button type="button" onclick="wsToEnd();if(window.wsNow)wsNow(true)">Back to the end</button></div>
<div id="chips" data-live="idle"><div class="chips">
{{range .Actions}}<form method="post" action="/do"><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="k" value="{{$.Row.Key}}"><input type="hidden" name="a" value="{{.A}}"><button>{{.Label}}</button></form>{{end}}
</div></div>
<div class="fresh">Live: this page keeps itself up to date.</div>
</main>
<div class="bar" id="bar" data-live="idle">
{{if .Keys}}{{if .Options}}<div class="hint">It is showing a menu. Pick an answer:</div><div class="keys" style="max-height:38vh;overflow-y:auto">
{{range .Options}}<form method="post" action="/do"><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="k" value="{{$.Row.Key}}"><input type="hidden" name="a" value="opt"><input type="hidden" name="n" value="{{.N}}"><input type="hidden" name="menu" value="{{$.Row.Menu}}"><button class="go">{{.N}} {{.Label}}</button></form>{{end}}</div>
<div class="hint" style="margin-top:.6em">Or press a key yourself:</div>{{else}}<div class="hint">It is showing a question. Read it under "Its screen now", then press:</div>{{end}}<div class="keys">
{{range .Keys}}<form method="post" action="/do"><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="k" value="{{$.Row.Key}}"><input type="hidden" name="a" value="key"><input type="hidden" name="key" value="{{.}}"><button>{{.}}</button></form>{{end}}
</div>{{else if .CanSend}}<form method="post" action="/do"><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="k" value="{{.Key}}"><input type="hidden" name="a" value="send">
<div class="row"><textarea name="text" rows="1" placeholder="Message {{.Name}}"></textarea><button class="go">Send</button></div></form>{{end}}
</div>{{end}}
<script>{{.JS}}</script>
{{if .IsList}}<script>wsLive(location.pathname+location.search,5000);</script>{{end}}
{{with .Row}}<script>wsLive('/row?k='+encodeURIComponent({{.Key}}),3000);</script>{{end}}
{{if .PushKey}}<script>
// Offered only where it can work and is not on yet: on an iPhone that is
// the pages opened from the home screen, not a Safari tab.
var wsKey={{.PushKey}};
function wsBytes(s){s=s.replace(/-/g,'+').replace(/_/g,'/');var r=atob(s),a=new Uint8Array(r.length);for(var i=0;i<r.length;i++)a[i]=r.charCodeAt(i);return a;}
function wsSay(t){document.getElementById('pushwhy').textContent=t;}
function wsB64(buf){var s='',a=new Uint8Array(buf);for(var i=0;i<a.length;i++)s+=String.fromCharCode(a[i]);return btoa(s).replace(/\+/g,'-').replace(/\//g,'_').replace(/=+$/,'');}
function wsHandIn(sub){return fetch('/subscribe',{method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify(sub)});}
if('serviceWorker' in navigator&&'PushManager' in window){
  navigator.serviceWorker.register('/sw.js').then(function(reg){return reg.pushManager.getSubscription();})
    .then(function(sub){
      var show=function(){document.getElementById('push').hidden=false;};
      if(!sub){show();return;}
      // Made with another key than the computer has now (its key file was
      // lost or replaced): no notification could arrive. Start over.
      var k=sub.options&&sub.options.applicationServerKey;
      if(k&&wsB64(k)!==wsKey){return sub.unsubscribe().then(show);}
      // Otherwise hand it in again, in case the computer has forgotten it.
      return wsHandIn(sub);
    }).catch(function(){});
}
function wsPush(){
  Notification.requestPermission().then(function(p){
    if(p!=='granted'){wsSay('Not allowed. Allow notifications for ws in the phone\'s Settings.');return;}
    return navigator.serviceWorker.ready.then(function(reg){
      return reg.pushManager.subscribe({userVisibleOnly:true,applicationServerKey:wsBytes(wsKey)});
    }).then(function(sub){
      return wsHandIn(sub);
    }).then(function(r){
      if(r.ok){document.getElementById('push').hidden=true;}else{wsSay('The computer did not take it ('+r.status+').');}
    });
  }).catch(function(e){wsSay('Did not work: '+e);});
}
</script>{{else}}<script>if('serviceWorker' in navigator)navigator.serviceWorker.register('/sw.js').catch(function(){});</script>{{end}}
</body></html>`))

var (
	mdCode = regexp.MustCompile("`([^`\n]+)`")
	mdBold = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	mdHead = regexp.MustCompile(`(?m)^#{1,6} +(.+)$`)
)

var (
	// A Markdown link, a bare address, and a pull request or issue as
	// owner/repo#number. In text that is already escaped as HTML.
	linkMD = regexp.MustCompile(`\[([^\]\n]+)\]\((https?://[^\s)]+)\)`)
	// Not after ">" or a quote: that is inside a link linkMD has made.
	linkURL = regexp.MustCompile(`(^|[\s(])(https?://[^\s<)]+[^\s<).,;:!?])`)
	linkRef = regexp.MustCompile(`(^|[\s(])([A-Za-z0-9][\w.-]*/[\w.-]+)#(\d+)\b`)
)

// linkify makes the addresses and pull request references in text that is
// already escaped as HTML into links. They open outside the app, in the
// browser.
func linkify(escaped string) string {
	const a = `<a class="b" target="_blank" rel="noopener" href="`
	out := linkMD.ReplaceAllString(escaped, a+`$2">$1</a>`)
	out = linkURL.ReplaceAllString(out, `$1`+a+`$2">$2</a>`)
	return linkRef.ReplaceAllString(out, `$1`+a+`https://github.com/$2/issues/$3">$2#$3</a>`)
}

// linked is plain text as HTML with its links made tappable.
func linked(s string) template.HTML { return template.HTML(linkify(html.EscapeString(s))) }

// mdLite shows a session's message with the little Markdown that matters
// on a phone: links, code, bold and headings. Everything else stays as
// written.
func mdLite(s string) template.HTML {
	out := linkify(html.EscapeString(strings.TrimSpace(s)))
	out = mdCode.ReplaceAllString(out, "<code>$1</code>")
	out = mdBold.ReplaceAllString(out, "<b>$1</b>")
	out = mdHead.ReplaceAllString(out, "<b>$1</b>")
	return template.HTML(out)
}
