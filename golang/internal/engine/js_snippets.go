package engine

const attSel = `[data-testid^="hatch-chat-attachment-presentation-"]`

const quotaSettingsJS = `(() => {
    const visible = e => e.getClientRects().length > 0
        && getComputedStyle(e).visibility !== 'hidden';
    const labels = ['Settings', '設定', '设置'];
    const b = [...document.querySelectorAll('[data-testid="hatch-dock-more"]')].find(visible)
        || [...document.querySelectorAll('button,[role=button]')].find(e =>
            visible(e) && labels.includes((e.getAttribute('aria-label') || '').trim()));
    if (!b) return null;
    const r = b.getBoundingClientRect();
    return JSON.stringify({x:Math.round(r.x+r.width/2),y:Math.round(r.y+r.height/2)});
})()`

const quotaMenuJS = `(() => {
    const visible = e => e.getClientRects().length > 0
        && getComputedStyle(e).visibility !== 'hidden';
    const labels = ['Settings', '設定', '设置'];
    const exact = e => labels.includes((e.textContent || '').trim());
    const b = [...document.querySelectorAll('[role=menuitem]')].find(e =>
        visible(e) && (exact(e) || [...e.querySelectorAll('span,div')].some(exact)))
        || [...document.querySelectorAll('[role=menu] button,[role=menu] span,[role=menu] div')]
            .find(e => visible(e) && exact(e));
    if (!b) return null;
    const r = b.getBoundingClientRect();
    return JSON.stringify({x:Math.round(r.x+r.width/2),y:Math.round(r.y+r.height/2)});
})()`

const quotaDialogJS = `(() => {
    const d = [...document.querySelectorAll('[role=dialog],[aria-modal=true]')]
        .find(e => e.getClientRects().length > 0 && getComputedStyle(e).visibility !== 'hidden');
    return d ? (d.innerText || '') : '';
})()`

const attJS = `(function(){
var list = []; var seen = new Set();
function addEl(el, tid){
  if(!el || seen.has(el)) return;
  seen.add(el);
  if(el.closest('form, [class*=chat-user-bubble], [class*="group/msg"]')) return;
  var v = el.querySelector('video') || (el.tagName === 'VIDEO' ? el : null);
  var img = el.querySelector('img') || (el.tagName === 'IMG' ? el : null);
  var isVid = (tid || '').includes('video') || !!v;
  var primary = isVid ? (v || img) : (img || v);
  var src = primary ? (primary.currentSrc || primary.src || '') : '';
  var wrap = el.querySelector('[data-hatch-video-wrapper]');
  if(src && !seen.has(src)){
    seen.add(src);
    list.push({
      tid: tid || el.getAttribute('data-testid') || (isVid ? 'video' : 'image'),
      hasVideo: !!v,
      hasImg: !!img,
      src: src,
      vSrc: v ? (v.currentSrc || v.src || '') : '',
      iSrc: img ? (img.currentSrc || img.src || '') : '',
      w: primary ? (primary.videoWidth || primary.naturalWidth || 0) : 0,
      h: primary ? (primary.videoHeight || primary.naturalHeight || 0) : 0,
      videoWrapper: !!wrap,
      videoReady: wrap ? (wrap.getAttribute('data-hatch-video-ready') || '') : '',
      label: (wrap || el).getAttribute('aria-label') || ''
    });
  }
}
document.querySelectorAll('[data-testid^="hatch-chat-attachment-presentation-"]').forEach(function(a){ addEl(a, a.getAttribute('data-testid')); });
document.querySelectorAll('div[class*="hatch-agent-bubble-bg"] img, div[class*="hatch-agent-bubble-bg"] video').forEach(function(m){
  var s = m.currentSrc || m.src || '';
  if(s && !s.includes('avatar') && !s.includes('emoji')) addEl(m.parentElement || m, 'agent-media');
});
return JSON.stringify(list);
})()`

const sendButtonJS = `(function(){
    function visible(e){
        return e.getClientRects().length > 0
            && getComputedStyle(e).visibility !== 'hidden';
    }
    var ta = document.activeElement;
    if (!ta || !ta.matches('textarea') || !visible(ta)) {
        ta = Array.from(document.querySelectorAll('textarea')).find(visible);
    }
    if (!ta) return null;
    var label = /^(?:send(?:\s+message)?|发送(?:消息)?|發送(?:訊息)?|傳送(?:訊息)?|送出)$/i;
    var testId = /^(?:hatch-composer-send-button|composer-send-button|send-button)$/i;
    function isSend(b){
        if (!visible(b) || b.closest('aside,nav,[role="navigation"],'
            + 'div[class*="chat-user-bubble"],div[class*="group/msg"],'
            + 'div[class*="hatch-chat-groupable-bubble"]')) return false;
        return label.test((b.getAttribute('aria-label') || '').trim())
            || testId.test((b.getAttribute('data-testid') || '').trim())
            || label.test((b.innerText || '').trim());
    }
    for (var r = ta.parentElement; r && r !== document.body; r = r.parentElement) {
        var b = Array.from(r.querySelectorAll('button,[role="button"]')).find(isSend);
        if (b) return b;
        if (r.matches('form,main,[role="main"]')) break;
    }
    return null;
})()`

const sendDisabledJS = `b.disabled || b.matches(':disabled') || b.getAttribute('aria-disabled') === 'true' || b.closest('[inert]')`

const clickSendJS = `(function(){var b=` + sendButtonJS + `;if(!b)return 'no-button';if(` + sendDisabledJS + `)return 'disabled';b.click();return 'clicked';})()`

const setterJSFmt = `(function(t){var ta=document.querySelector('textarea');if(!ta) return 0;ta.focus();var s=Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype,'value').set;s.call(ta,t);ta.dispatchEvent(new Event('input',{bubbles:true}));ta.dispatchEvent(new Event('change',{bubbles:true}));return (ta.value||'').length;})(%s)`

const scrollBottomJS = `(function(){var els=[...document.querySelectorAll('*')].filter(function(e){var s=getComputedStyle(e);return (s.overflowY==='auto'||s.overflowY==='scroll')&&e.scrollHeight>e.clientHeight+100;});els.sort(function(a,b){return b.scrollHeight-a.scrollHeight;});if(els[0])els[0].scrollTop=els[0].scrollHeight;var s=document.scrollingElement||document.body;s.scrollTop=s.scrollHeight;var el=document.querySelector('textarea');if(el)el.scrollIntoView({block:'end'});return 1;})()`

const waitAttachmentStateJS = `(function(){
    var bs=[].slice.call(document.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]'))
        .filter(function(b){return /hatch-agent-bubble-bg/.test(b.className||'');});
    var lastTxt = bs.length ? (bs[bs.length-1].innerText||'').trim() : '';
    var hasStop = !!(document.querySelector('[data-testid="hatch-composer-stop-button"]')
        || document.querySelector('button[aria-label*="Stop" i]')
        || document.querySelector('button[aria-label*="停止"]'));
    var tail = document.body ? (document.body.innerText||'').slice(-1200) : '';
    return JSON.stringify({cnt: bs.length, txt: lastTxt, stop: hasStop, tail: tail,
        path: location.pathname || '', href: location.href || ''});
})()`

const openVideoViewerJSFmt = `(function(src){
  var img=[...document.querySelectorAll('img')].find(function(m){return (m.currentSrc||m.src||'')===src;});
  if(!img) return 'no-poster';
  var box=img.closest('[data-testid^="hatch-chat-attachment-presentation-"]');
  var b=img.closest('button,[role=button]');
  if(!b||!box||!box.contains(b)) return 'no-button';
  if(b.disabled||b.getAttribute('aria-disabled')==='true') return 'disabled';
  b.click(); return 'clicked';
})(%s)`

const viewerVideoJSFmt = `(function(stale){
  var best=null;
  document.querySelectorAll('video').forEach(function(v){
    var s=v.currentSrc||v.src||'';
    if(!s||stale.indexOf(s)!==-1) return;
    if(!v.closest('[role=dialog],[aria-modal=true]')) return;
    if(!(v.videoWidth>0)||!(v.videoHeight>0)) return;
    if(!(v.duration>0)||!isFinite(v.duration)) return;
    var area=v.videoWidth*v.videoHeight;
    if(!best||area>best.area) best={src:s,w:v.videoWidth,h:v.videoHeight,area:area,dur:v.duration};
  });
  return JSON.stringify(best);
})(%s)`

const dialogVideoSrcsJS = `JSON.stringify([].slice.call(document.querySelectorAll('[role=dialog] video,[aria-modal=true] video')).map(function(v){return v.currentSrc||v.src||'';}))`

const builtinOptionJS = `(function(){
  var bs=[].slice.call(document.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]'))
    .filter(function(b){return /hatch-agent-bubble-bg/.test(b.className||'');});
  if(!bs.length) return '';
  var last=bs[bs.length-1];
  function txt(e){return (e.innerText||e.textContent||'').replace(/\s+/g,' ').trim();}
  var cands=[].slice.call(last.querySelectorAll(
    'button,a,[role="button"],[role="option"],[role="menuitem"],[tabindex]'));
  var hits=cands.filter(function(e){
    var t=txt(e);
    if(!t||t.length>160) return false;
    if(!e.getClientRects().length) return false;
    if(/MuseGate|不接|没接|待生成清单|拒绝|不要用|不用内置/.test(t)) return false;
    return /内置|built[-\s]?in/i.test(t);
  });
  var best=hits.filter(function(e){return !hits.some(function(o){return o!==e&&e.contains(o);});})[0];
  if(!best) return '';
  if(best.disabled||best.getAttribute('aria-disabled')==='true') return 'disabled';
  var r=best.getBoundingClientRect();
  best.click();
  return JSON.stringify({t:txt(best), x:r.left+r.width/2, y:r.top+r.height/2});
})()`

const activityJS = `(function(){var bs=[].slice.call(document.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]')).filter(function(b){return /hatch-agent-bubble-bg/.test(b.className||'');});var lastTxt=bs.length?(bs[bs.length-1].innerText||''):'';var stop=!!(document.querySelector('[data-testid="hatch-composer-stop-button"]')||document.querySelector('button[aria-label*="Stop" i]')||document.querySelector('button[aria-label*="停止"]'));return JSON.stringify({cnt:bs.length,len:lastTxt.length,stop:stop});})()`

const extractJSFmt = `(async function(src, expect){
  try{
    var u = src;
    if(!u) return JSON.stringify({ok:false,err:'no-media-src'});
    var r = await fetch(u);
    if(!r.ok) return JSON.stringify({ok:false,err:'media-http-'+r.status});
    var b = await r.blob();
    var ab = await b.arrayBuffer();
    var bytes = new Uint8Array(ab);
    var s = '';
    for(var i=0; i<bytes.length; i+=65536){
      s += String.fromCharCode.apply(null, bytes.subarray(i, i+65536));
    }
    return JSON.stringify({ok:true, mime:b.type||'', size:b.size, url:u, b64:btoa(s)});
  }catch(e){
    return JSON.stringify({ok:false, err:String(e)});
  }
})(%s, %s)`

const imgFilterJS = `function __m2aIsNoiseImg(el,src){if(!src)return true;if(/^data:image\/svg\+xml/i.test(src)||/\.svg(?:$|[?#])/i.test(src))return true;if(el.closest&&el.closest('nav,aside,[role="navigation"],form,[class*="chat-user-bubble"]'))return true;var cls=(el.className&&typeof el.className==='string')?el.className:'';var alt=(el.getAttribute&&el.getAttribute('alt')||'').trim();var meta=(src+' '+cls+' '+alt).toLowerCase();if(/(?:^|[^a-z])(avatar|emoji|favicon|sprite|spinner|loader)(?:[^a-z]|$)|s2\/favicons|\/favicons?\//i.test(meta))return true;var nw=el.naturalWidth||0,nh=el.naturalHeight||0;var r=el.getBoundingClientRect?el.getBoundingClientRect():{width:0,height:0};var rw=r.width||el.width||0,rh=r.height||el.height||0;if(nw>0&&nh>0){if(Math.max(nw,nh)<80||Math.min(nw,nh)<48)return true;}else if(rw>0&&rh>0){if(Math.max(rw,rh)<80||Math.min(rw,rh)<48)return true;}else{return true;}return false;}function __m2aCleanAlt(el){var alt=(el.getAttribute&&el.getAttribute('alt')||'').replace(/[\[\]\r\n]+/g,' ').replace(/\s+/g,' ').trim();return alt||'image';}`

const domToMDHelper = imgFilterJS + `function __m2aMd(root){function walk(n,inPre){if(!n)return '';if(n.nodeType===3){return inPre?(n.nodeValue||''):(n.nodeValue||'').replace(/[\t\r\n]+/g,' ');}if(n.nodeType!==1)return '';var tag=(n.tagName||'').toLowerCase();if(tag==='button'||tag==='svg'||tag==='style'||tag==='script'||tag==='noscript')return '';if((n.getAttribute&&n.getAttribute('role')==='button')||(n.getAttribute&&n.getAttribute('aria-hidden')==='true'))return '';if(tag==='img'){var src=(n.currentSrc||n.getAttribute('src')||n.src||'').trim();if(!src||__m2aIsNoiseImg(n,src))return '';if(/^https?:\/\//i.test(src)&&!/^https?:\/\/([^\/]*\.)?(muse\.ai|meta\.ai|fbcdn\.net)(\/|$)/i.test(src)){return '\n!['+__m2aCleanAlt(n)+']('+src+')\n';}return '';}if(tag==='br')return '\n';if(tag==='pre'){var code=n.innerText||'';return '\n` + "```" + `\n'+code.replace(/^\n+|\n+$/g,'')+'\n` + "```" + `\n';}var out='';for(var c=n.firstChild;c;c=c.nextSibling)out+=walk(c,inPre);if(tag==='code'){var t=out.trim();return t?('` + "`" + `'+t+'` + "`" + `'):'';}if(tag==='strong'||tag==='b'){var t=out.trim();return t?('**'+t+'**'):'';}if(tag==='em'||tag==='i'){var t=out.trim();return t?('*'+t+'*'):'';}if(tag==='a'){var href=(n.getAttribute&&n.getAttribute('href'))||'';var t=out.trim();if(/^https?:\/\//i.test(href)){return (t&&t!==href)?('['+t+']('+href+')'):href;}return out;}if(/^h[1-6]$/.test(tag)){var t=out.trim();return t?('\n\n**'+t+'**\n'):'';}if(tag==='li'){var t=out.trim();return t?('\n- '+t):'';}if(tag==='p'||tag==='blockquote'||tag==='ul'||tag==='ol'||tag==='tr'){return '\n'+out.trim()+'\n';}if(tag==='div'){return '\n'+out+'\n';}return out;}return walk(root,false).replace(/[ \t]+\n/g,'\n').replace(/\n[ \t]+/g,'\n').replace(/\n{3,}/g,'\n\n').trim();}`

const chatImagesJSFmt = `(function(baseBubbleCount){` + imgFilterJS + `var out=[];var seen=new Set();var pending=false;function pushImg(el,attTid){if(!el)return;var src=(el.currentSrc||el.getAttribute('src')||el.src||'').trim();if(!el.complete||(!el.naturalWidth&&!el.naturalHeight)){pending=true;}if(!src||seen.has(src)||__m2aIsNoiseImg(el,src))return;seen.add(src);out.push({src:src,alt:__m2aCleanAlt(el),w:el.naturalWidth||0,h:el.naturalHeight||0,att_tid:attTid||''});}var scope=document.querySelector('main,[class*="chat-scroll"],[class*="hatch-chat-scroll"]')||document.body;var ubs=[].slice.call(scope.querySelectorAll('[class*="chat-user-bubble"]'));var lastUser=(baseBubbleCount>=0&&ubs.length)?ubs[ubs.length-1]:null;function isAfterUser(el){return !lastUser||!!(lastUser.compareDocumentPosition(el)&4);}var bs=[].slice.call(scope.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]')).filter(function(b){return /hatch-agent-bubble-bg/.test(b.className||'');});var startIdx=baseBubbleCount<0?0:((baseBubbleCount>0&&baseBubbleCount<bs.length)?baseBubbleCount:Math.max(0,bs.length-1));for(var i=startIdx;i<bs.length;i++){if(!isAfterUser(bs[i]))continue;bs[i].querySelectorAll('img').forEach(function(img){var box=img.closest('[data-testid^="hatch-chat-attachment-presentation-"]');pushImg(img,box?(box.getAttribute('data-testid')||''):'');});}document.querySelectorAll('[data-testid^="hatch-chat-attachment-presentation-"]').forEach(function(box){if(box.closest('form,[class*="chat-user-bubble"],[class*="group/msg"]'))return;if(!isAfterUser(box))return;var tid=box.getAttribute('data-testid')||'';var imgs=box.querySelectorAll('img');if(!imgs.length){pending=true;}imgs.forEach(function(img){pushImg(img,tid);});});return JSON.stringify({items:out,pending:pending});})(%d)`

const agentCountJS = `(function(){var bs=[].slice.call(document.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]'));var n=0;for(var i=0;i<bs.length;i++){if(/hatch-agent-bubble-bg/.test(bs[i].className||''))n++;}return String(n);})()`

const pollChatJS = `(function(){` + domToMDHelper + `var els=[...document.querySelectorAll('*')].filter(function(e){var s=getComputedStyle(e);return (s.overflowY==='auto'||s.overflowY==='scroll')&&e.scrollHeight>e.clientHeight+100;});els.sort(function(a,b){return b.scrollHeight-a.scrollHeight;});if(els[0])els[0].scrollTop=els[0].scrollHeight;var scope=document.querySelector('main,[class*="chat-scroll"],[class*="hatch-chat-scroll"]')||document.body;var ubs=[].slice.call(scope.querySelectorAll('[class*="chat-user-bubble"]'));var lastUser=ubs.length?ubs[ubs.length-1]:null;var bs=[].slice.call(scope.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]')).filter(function(b){return /hatch-agent-bubble-bg/.test(b.className||'');});var nonEmpty=[];var lastAgentEl=null;bs.forEach(function(b){var t=__m2aMd(b);if(t.length>0){nonEmpty.push(t);lastAgentEl=b;}});var txt=nonEmpty.length?nonEmpty[nonEmpty.length-1]:'';var afterUser=true;if(lastUser&&lastAgentEl){afterUser=!!(lastUser.compareDocumentPosition(lastAgentEl)&4);}var stop=!!(document.querySelector('[data-testid="hatch-composer-stop-button"]')||document.querySelector('button[aria-label*="Stop" i]')||document.querySelector('button[aria-label*="停止"]'));return JSON.stringify({cnt:nonEmpty.length,total:bs.length,txt:txt,stop:stop,after_user:afterUser});})()`

const findHatchRPCJS = `
function findRpc(root) {
    if (!root) return null;
    var fk = Object.keys(root).find(function(k){
        return k.indexOf('__reactFiber$') === 0 || k.indexOf('__reactContainer$') === 0;
    });
    var start = fk ? root[fk] : null;
    if (!start) return null;
    var stack = [start];
    var seen = new Set();
    while (stack.length) {
        var f = stack.pop();
        if (!f || seen.has(f)) continue;
        seen.add(f);
        var mp = f.memoizedProps;
        if (mp && mp.value && typeof mp.value === 'object'
            && typeof mp.value.sendRequest === 'function'
            && 'gatewayUrl' in mp.value) {
            return mp.value;
        }
        if (f.child) stack.push(f.child);
        if (f.sibling) stack.push(f.sibling);
    }
    return null;
}
var rpc = findRpc(document.body) || findRpc(document.documentElement) || findRpc(document.getElementById('__next'));
if (!rpc) {
    var els = document.querySelectorAll('body > div, [data-hatch-shell-hydration-state], main');
    for (var i = 0; i < els.length && !rpc; i++) rpc = findRpc(els[i]);
}
`

const openViewerJSFmt = `(function(src){
  var img=[...document.querySelectorAll('img')].find(function(m){return (m.currentSrc||m.src||'')===src;});
  if(!img) return 'no-thumbnail';
  var box=img.closest('[data-testid^="hatch-chat-attachment-presentation-"]');
  var b=img.closest('button,[role=button]');
  if(!b||!box||!box.contains(b)) return 'no-button';
  if(b.disabled||b.getAttribute('aria-disabled')==='true') return 'disabled';
  b.click(); return 'clicked';
})(%s)`

const viewerImgJSFmt = `(function(src, minW){
  var best=null;
  document.querySelectorAll('img').forEach(function(m){
    var s=m.currentSrc||m.src||'';
    if(!s||s===src||!m.complete||!(m.naturalWidth>minW)) return;
    if(m.closest('[data-testid^="hatch-chat-attachment-presentation-"]')) return;
    var area=m.naturalWidth*m.naturalHeight;
    if(!best||area>best.area) best={src:s,w:m.naturalWidth,h:m.naturalHeight,area:area,
      dialog:!!m.closest('[role=dialog],[aria-modal=true]')};
  });
  return JSON.stringify(best);
})(%s, %d)`

const closeViewerJS = `(function(){var t=document.activeElement||document.body;['keydown','keyup'].forEach(function(k){t.dispatchEvent(new KeyboardEvent(k,{key:'Escape',code:'Escape',keyCode:27,which:27,bubbles:true,cancelable:true}));});return 1;})()`

const closeViewerBtnJS = `(function(){var d=document.querySelector('[role=dialog],[aria-modal=true]');if(!d)return 'none';var b=d.querySelector('button[aria-label="Close" i],button[aria-label*="close" i],button[aria-label*="关闭"]');if(!b)return 'no-button';b.click();return 'clicked';})()`

const dialogOpenJS = `!!document.querySelector('[role=dialog],[aria-modal=true]')`

const downloadFallbackJSFmt = `(function(src){
    var media=[...document.querySelectorAll('img,video')]
        .find(m=>(m.currentSrc||m.src||'')===src);
    var node=media && media.closest('[data-testid^="hatch-chat-attachment-presentation-"]');
    if(!node) return 'none';
    node=node.closest('[class*="group/widget-presentation"]')||node;
    var b=[...node.querySelectorAll('button,[role=button]')]
        .find(x=>/下载|保存|download/i.test(x.getAttribute('aria-label')||''));
    if(!b) return 'none';
    b.click();return 'ok';
})(%s)`

const clearAttachmentsJS = `(function(){var btns=Array.from(document.querySelectorAll('button[aria-label]')).filter(function(b){var al=b.getAttribute('aria-label')||'';return /remove\s*attachment|移除附件|删除附件|移除|删除/i.test(al);});btns.forEach(function(b){b.click();});Array.from(document.querySelectorAll('input[type="file"]')).forEach(function(inp){inp.value='';});return btns.length;})()`

const composerRootsJS = `
function __composerRoots(){
    var ov = document.querySelector('[data-testid="hatch-composer-placeholder-overlay"]');
    var legacy = ov ? (ov.closest('form') || ov.parentElement.parentElement.parentElement) : null;
    if (legacy) return [legacy];
    var ta = document.querySelector('textarea');
    if (!ta) return [];
    var form = ta.closest('form');
    if (form) return [form];
    var out = [], el = ta.parentElement;
    for (var i = 0; i < 4 && el && el !== document.body; i++) { out.push(el); el = el.parentElement; }
    return out;
}
`

const fileInputJS = `(function(){` + composerRootsJS + `
var inputs = Array.from(document.querySelectorAll('input[type="file"]'));
var roots = __composerRoots();
for (var r of roots) {
    var hit = inputs.find(function(x){ return r.contains(x); });
    if (hit) return hit;
}
return null;
})()`

const attachedCountJS = `(function(){` + composerRootsJS + `
var rx = /remove\s*attachment|移除附件|删除附件/i;
var bubble = '[class*=chat-user-bubble], [class*="group/msg"], [class*=hatch-chat-groupable-bubble]';
var roots = __composerRoots();
for (var r of roots) {
    var n = Array.from(r.querySelectorAll('button[aria-label]')).filter(function(b){
        return rx.test(b.getAttribute('aria-label') || '') && !b.closest(bubble);
    }).length;
    if (n) return n;
}
return 0;
})()`
