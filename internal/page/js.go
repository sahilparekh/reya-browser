package page

// Functions run in our isolated world, never in the page's own world. Each
// is a single function declaration called with Runtime.callFunctionOn on an
// element (this) or on the world's global object. They define no globals,
// write nothing to the DOM, and carry no names a page could look for.

// jsConnected reports whether the element is in a document.
const jsConnected = `function(){return this.isConnected}`

// jsAccepts reports whether a hit-test receiver r counts as hitting the
// element: the element itself, a shadow-including descendant, or a label
// whose control is the element.
const jsAccepts = `function(r){
var t=this;
for(var n=r;n;n=n.parentNode||n.host){if(n===t)return true}
for(var m=r;m;m=m.parentNode||m.host){if(m.tagName==='LABEL'&&m.control===t)return true}
return false}`

// jsEnabled reports whether the element is disabled (natively, through a
// disabled fieldset, or with aria-disabled) and lists the required fields
// of its form that are still empty.
const jsEnabled = `function(){
var el=this,dis=false;
if(el.disabled)dis=true;
var fs=el.closest&&el.closest('fieldset[disabled]');
if(fs){var lg=fs.querySelector('legend');if(!(lg&&lg.contains(el)))dis=true}
var ad=el.closest&&el.closest('[aria-disabled="true"]');if(ad)dis=true;
var req=[];
if(dis){var form=el.form||(el.closest&&el.closest('form'));
if(form){var fields=form.querySelectorAll('[required],[aria-required="true"]');
for(var i=0;i<fields.length&&req.length<5;i++){var f=fields[i];var v=('value' in f)?f.value:f.textContent;
if(f.type==='checkbox'||f.type==='radio'){if(f.checked)continue}else if(v&&String(v).trim()!=='')continue;
var lab=(f.labels&&f.labels[0]&&f.labels[0].innerText)||f.getAttribute('aria-label')||f.getAttribute('placeholder')||f.name||f.id||f.tagName.toLowerCase();
lab=String(lab).trim().replace(/\s+/g,' ');req.push(lab.length>400?f.tagName.toLowerCase():lab)}}}
return {disabled:dis,required:req}}`

// jsEditable is a script function that reports whether the browser lets a person edit what an
// element contains: it is contenteditable or inside such an element, its document is in design
// mode, or a style sheet made it so (-webkit-user-modify), which isContentEditable does not tell.
// Every script that asks whether an element is a text field asks it this way, so that what
// counts as a field is the same for the lock, for what is shown and for what is recorded.
const jsEditable = `function(e){if(!e||e.nodeType!==1)return false;if(e.isContentEditable)return true;
try{var w=e.ownerDocument&&e.ownerDocument.defaultView,m=w&&w.getComputedStyle(e).webkitUserModify;return !!m&&m.indexOf('read-write')===0}catch(x){return false}}`

// jsField describes what kind of field the element is. Whether it is read-only is what the browser
// allows: a native field is locked by its readonly attribute, on the types that have one, and not by
// aria-readonly, which only assistive technology is told. Any other element has only the latter.
const jsField = `function(){
var el=this,tag=el.tagName||'',t=(el.type||'').toLowerCase(),role=(el.getAttribute&&el.getAttribute('role'))||'';
var text={'':1,text:1,email:1,password:1,search:1,tel:1,url:1,number:1};
var direct={date:1,'datetime-local':1,month:1,week:1,time:1,color:1,range:1};
var kind='other';
if(tag==='SELECT')kind='select';
else if(tag==='TEXTAREA')kind='textarea';
else if(tag==='INPUT'){if(text[t])kind='text';else if(t==='checkbox'||t==='radio')kind=t;else if(t==='file')kind='file';else if(direct[t])kind='direct';else kind='button'}
else if((` + jsEditable + `)(el))kind='contenteditable';
else if(role==='textbox'||role==='searchbox')kind='ariatext';
else if(role==='checkbox'||role==='switch'||role==='menuitemcheckbox')kind='ariacheck';
else if(role==='radio'||role==='menuitemradio')kind='ariaradio';
else if(role==='combobox'||role==='listbox')kind='custom-select';
var ac=(el.getAttribute&&el.getAttribute('autocomplete'))||'';
var ro=tag==='INPUT'||tag==='TEXTAREA'?!!el.readOnly&&(kind==='text'||kind==='textarea'||kind==='direct'&&t!=='color'&&t!=='range'):
tag!=='SELECT'&&!!el.getAttribute&&el.getAttribute('aria-readonly')==='true';
return {kind:kind,tag:tag.toLowerCase(),type:t,role:role,readonly:ro,
multiple:!!el.multiple,maxlength:(el.maxLength>0?el.maxLength:0),otp:ac==='one-time-code',
restricted:!!(el.getAttribute&&(el.getAttribute('pattern')||el.getAttribute('inputmode')))}}`

// jsFocusState finds the deep active element (through open shadow roots
// and same-origin frames) and reports whether it is this element or inside
// it, whether it is a text field, and a description: the element, and its
// name (label, placeholder, or the text of an element that is not a field),
// which the caller masks whole before shortening it. The name of a field
// never holds what the field holds: it goes into messages, where a value
// the page put in a field must not show.
const jsFocusState = `function(){
var ED=` + jsEditable + `;
function editable(a){if(!a)return false;if(ED(a))return true;var tag=a.tagName,t=(a.type||'').toLowerCase();
if(tag==='TEXTAREA')return !a.readOnly&&!a.disabled;
if(tag==='INPUT'){var ok={'':1,text:1,email:1,password:1,search:1,tel:1,url:1,number:1};return !!ok[t]&&!a.readOnly&&!a.disabled}
var r=a.getAttribute&&a.getAttribute('role');return r==='textbox'||r==='searchbox'}
function desc(a){if(!a)return 'nothing';var tag=(a.tagName||'').toLowerCase();if(tag==='body'||tag==='html')return 'the page body';
var r=a.getAttribute&&a.getAttribute('role');return '<'+tag+(r?' role='+r:'')+'>'}
function nameOf(a){if(!a)return '';var tag=(a.tagName||'').toLowerCase();if(tag==='body'||tag==='html')return '';
var ro=(a.getAttribute&&a.getAttribute('role'))||'';
var field=tag==='input'||tag==='textarea'||tag==='select'||ED(a)||ro==='textbox'||ro==='searchbox'||ro==='combobox'||ro==='spinbutton';
var lab=a.labels&&a.labels[0];if(lab&&lab.querySelector('textarea,[contenteditable]'))lab=null;
var name=(a.getAttribute&&(a.getAttribute('aria-label')||a.getAttribute('placeholder')))||(lab&&lab.innerText)||(!field&&a.innerText)||'';
return String(name).trim().replace(/\s+/g,' ').slice(0,4096)}
var t=this,root=t.getRootNode?t.getRootNode():document,self=false;
if(root.activeElement===t){self=true;var h=root.host;
while(h){var hr=h.getRootNode();if(hr.activeElement!==h){self=false;break}h=hr.host}}
var a=document.activeElement;
for(var i=0;i<20&&a;i++){if(a.shadowRoot&&a.shadowRoot.activeElement){a=a.shadowRoot.activeElement;continue}
if(a.tagName==='IFRAME'||a.tagName==='FRAME'){try{var cd=a.contentDocument;if(cd&&cd.activeElement&&cd.activeElement!==cd.body){a=cd.activeElement;continue}}catch(e){}}break}
if(self)a=t;
var inside=self;if(!inside&&a){for(var n=a;n;n=n.parentNode||n.host){if(n===t){inside=true;break}}}
return {inside:inside,editable:editable(a),desc:desc(a),name:nameOf(a),self:self}}`

// jsNameHoldsField reports whether name, the accessible name the browser computed for this
// element, repeats what a text field holds: the element itself, a field inside it (through open
// shadow roots), inside one of its labels, or inside an element aria-labelledby names. A text of
// four characters or more counts anywhere in the name, a shorter one where it stands as a word.
// It only reads, in our isolated world, and answers yes when there is too much to look through.
const jsNameHoldsField = `function(name){
var Q='input,textarea,[contenteditable],[role=textbox],[role=searchbox],[role=combobox],[role=spinbutton]';
var SKIP=['checkbox','radio','button','submit','reset','file','image','range','color','hidden','password'];
function txt(f){var t=(f.tagName||'').toUpperCase();
if(t==='INPUT'){if(SKIP.indexOf((f.type||'text').toLowerCase())>=0)return '';return f.value||''}
if(t==='TEXTAREA')return f.value||'';return f.textContent||''}
function fold(s){return String(s).replace(/\s+/g,' ').trim()}
var nm=fold(name),seen=0,W=/[\p{L}\p{N}]/u;
function hit(f){var v=fold(txt(f));if(!v)return false;if(v.length>=4)return nm.indexOf(v)>=0;
for(var i=nm.indexOf(v);i>=0;i=nm.indexOf(v,i+1)){var a=i>0?nm[i-1]:' ',b=i+v.length<nm.length?nm[i+v.length]:' ';
if(!W.test(a)&&!W.test(b))return true}return false}
function scan(root){if(!root)return false;
if(root.nodeType===1&&root.matches(Q)&&hit(root))return true;
var all=root.querySelectorAll('*');
for(var i=0;i<all.length;i++){if(++seen>400)return true;var e=all[i];
if(e.matches(Q)&&hit(e))return true;
if(e.shadowRoot&&scan(e.shadowRoot))return true}
return false}
if(scan(this)||(this.shadowRoot&&scan(this.shadowRoot)))return true;
var ls=this.labels||[];for(var i=0;i<ls.length;i++)if(scan(ls[i]))return true;
var ids=((this.getAttribute&&this.getAttribute('aria-labelledby'))||'').split(/\s+/),r=this.getRootNode?this.getRootNode():document;
for(var j=0;j<ids.length;j++){if(!ids[j])continue;var t=r.getElementById?r.getElementById(ids[j]):document.getElementById(ids[j]);if(t&&scan(t))return true}
return false}`

// jsFocusEditableIn focuses the first text field inside the element
// (looking into open shadow roots) and describes it; null when none.
const jsFocusEditableIn = `function(){
function editable(a){if(a.isContentEditable)return true;var tag=a.tagName,t=(a.type||'').toLowerCase();
if(tag==='TEXTAREA')return !a.readOnly&&!a.disabled;
if(tag==='INPUT'){var ok={'':1,text:1,email:1,password:1,search:1,tel:1,url:1,number:1};return !!ok[t]&&!a.readOnly&&!a.disabled}
var r=a.getAttribute&&a.getAttribute('role');return r==='textbox'||r==='searchbox'}
function find(root){var all=root.querySelectorAll('*');for(var i=0;i<all.length;i++){var e=all[i];if(editable(e))return e;
if(e.shadowRoot){var f=find(e.shadowRoot);if(f)return f}}return null}
var e=editable(this)?this:find(this.shadowRoot||this);if(!e&&this.shadowRoot)e=find(this);
if(!e)return null;e.focus();return true}`

// jsValue reads the element's current text.
const jsValue = `function(){var el=this;if('value' in el&&(el.tagName==='INPUT'||el.tagName==='TEXTAREA'||el.tagName==='SELECT'))return String(el.value);
if((` + jsEditable + `)(el))return el.innerText.replace(/\n$/,'');return el.textContent||''}`

// jsFocusedValue reads the text of the deep active element.
const jsFocusedValue = `function(){var a=document.activeElement;
for(var i=0;i<20&&a;i++){if(a.shadowRoot&&a.shadowRoot.activeElement){a=a.shadowRoot.activeElement;continue}break}
if(!a)return '';if('value' in a&&(a.tagName==='INPUT'||a.tagName==='TEXTAREA'))return String(a.value);
if((` + jsEditable + `)(a))return a.innerText.replace(/\n$/,'');return ''}`

// jsSetValue sets a field's value through the native setter and fires
// input and change, as a person's edit would.
const jsSetValue = `function(v){if(v==null)v='';var el=this;var proto=el.tagName==='TEXTAREA'?HTMLTextAreaElement.prototype:HTMLInputElement.prototype;
var d=Object.getOwnPropertyDescriptor(proto,'value');if((` + jsEditable + `)(el)&&!('value' in el)){el.textContent=v}else if(d&&d.set){d.set.call(el,v)}else{el.value=v}
el.dispatchEvent(new Event('input',{bubbles:true,composed:true}));el.dispatchEvent(new Event('change',{bubbles:true}));
return ('value' in el)?String(el.value):el.textContent}`

// jsSelect selects options of a native <select> by value, then exact label,
// then case-insensitive label, and fires input and change once (the
// scripted fallback when keys and clicks did not choose them).
const jsSelect = `function(values){
var el=this,opts=Array.prototype.slice.call(el.options),chosen=[],missing=null;
function norm(s){return String(s).trim().replace(/\s+/g,' ')}
for(var i=0;i<values.length;i++){var v=values[i],hit=null;
for(var j=0;j<opts.length&&!hit;j++)if(opts[j].value===v)hit=opts[j];
for(var j=0;j<opts.length&&!hit;j++)if(norm(opts[j].label)===norm(v))hit=opts[j];
for(var j=0;j<opts.length&&!hit;j++)if(norm(opts[j].label).toLowerCase()===norm(v).toLowerCase())hit=opts[j];
if(!hit){missing=v;break}chosen.push(hit)}
var labels=opts.slice(0,11).map(function(o){return norm(o.label)});
if(missing!==null)return {missing:missing,options:labels};
if(chosen.length>1&&!el.multiple)return {multi:true,options:labels};
var changed=false;
for(var k=0;k<opts.length;k++){var want=chosen.indexOf(opts[k])>=0;if(!el.multiple&&!want)continue;if(opts[k].selected!==want){opts[k].selected=want;changed=true}}
if(changed){el.dispatchEvent(new Event('input',{bubbles:true,composed:true}));el.dispatchEvent(new Event('change',{bubbles:true}))}
return {selected:chosen.map(function(o){return norm(o.label)}),changed:changed}}`

// jsSelectPlan finds the options a select should have chosen (by value,
// then exact label, then case-insensitive label) without changing it, and
// for a single option the shortest start of its label that no other
// option's label shares (what type-ahead needs).
const jsSelectPlan = `function(values){
var el=this,opts=Array.prototype.slice.call(el.options),chosen=[],missing=null;
function norm(s){return String(s).trim().replace(/\s+/g,' ')}
for(var i=0;i<values.length;i++){var v=values[i],hit=null;
for(var j=0;j<opts.length&&!hit;j++)if(opts[j].value===v)hit=opts[j];
for(var j=0;j<opts.length&&!hit;j++)if(norm(opts[j].label)===norm(v))hit=opts[j];
for(var j=0;j<opts.length&&!hit;j++)if(norm(opts[j].label).toLowerCase()===norm(v).toLowerCase())hit=opts[j];
if(!hit){missing=v;break}if(chosen.indexOf(hit)<0)chosen.push(hit)}
var labels=opts.slice(0,11).map(function(o){return norm(o.label)});
if(missing!==null)return {missing:missing,options:labels};
if(chosen.length>1&&!el.multiple)return {multi:true,options:labels};
var changed=false;
for(var k=0;k<opts.length;k++){if(opts[k].selected!==(chosen.indexOf(opts[k])>=0))changed=true}
var prefix='';if(chosen.length===1){var t=norm(chosen[0].label),lt=t.toLowerCase();
var others=opts.filter(function(o){return o!==chosen[0]&&!o.disabled}).map(function(o){return norm(o.label).toLowerCase()});
var k=1;while(k<lt.length&&others.some(function(o){return o.slice(0,k)===lt.slice(0,k)}))k++;prefix=t.slice(0,k)}
return {selected:chosen.map(function(o){return norm(o.label)}),indices:chosen.map(function(o){return o.index}),changed:changed,multiple:!!el.multiple,prefix:prefix}}`

// jsSelectedIndices lists the indices of a select's selected options.
const jsSelectedIndices = `function(){return Array.prototype.map.call(this.selectedOptions,function(o){return o.index})}`

// jsOptionAt returns a select's option at an index.
const jsOptionAt = `function(i){return this.options[i]||null}`

// jsMoving reports whether a finite transition or animation is running on
// the element or an ancestor and changes position or size.
const jsMoving = `function(){var el=this,doc=el.ownerDocument;if(!doc||!doc.getAnimations)return false;
var chain=[];for(var e=el;e;e=e.parentElement||(e.getRootNode&&e.getRootNode().host)||null)chain.push(e);
var re=/^(left|top|right|bottom|inset|transform|translate|rotate|scale|margin|padding|width|height|offset|zoom)/;
function css(p){return p.replace(/[A-Z]/g,function(c){return '-'+c.toLowerCase()})}
return doc.getAnimations().some(function(a){if(a.playState!=='running'||!a.effect)return false;
var t=a.effect.target;if(!t||chain.indexOf(t)<0)return false;
var tm=a.effect.getComputedTiming?a.effect.getComputedTiming():{};if(tm.endTime===Infinity)return false;
if(typeof a.transitionProperty==='string')return re.test(a.transitionProperty);
var kf=a.effect.getKeyframes?a.effect.getKeyframes():[];
return kf.some(function(k){return Object.keys(k).some(function(p){return re.test(css(p))})})})}`

// jsChecked reports the element's checked state: "true", "false" or "mixed".
const jsChecked = `function(){var el=this;
if(el.tagName==='INPUT'&&(el.type==='checkbox'||el.type==='radio'))return el.indeterminate?'mixed':String(el.checked);
var a=el.getAttribute('aria-checked');if(a==='true'||a==='false'||a==='mixed')return a;
var p=el.getAttribute('aria-pressed');if(p==='true'||p==='false'||p==='mixed')return p;
var inner=el.querySelector&&el.querySelector('input[type=checkbox],input[type=radio]');if(inner)return String(inner.checked);
return ''}`

// jsLabelOf returns the element's label, the first that can be seen when it
// has several (or the label wrapping it).
const jsLabelOf = `function(){var l=this.labels||[];for(var i=0;i<l.length;i++){if((` + jsVisible + `).call(l[i]))return l[i]}
return l[0]||(this.closest&&this.closest('label'))||null}`

// jsCenter scrolls the element to the middle of its scroll containers.
const jsCenter = `function(){this.scrollIntoView({block:'center',inline:'center'});return true}`

// jsScrollState reports the scroll position of the element's nearest
// scrollable ancestor-or-self.
const jsScrollState = `function(){var el=this;
function scrollable(e){if(!e||e.nodeType!==1)return false;var s=getComputedStyle(e);var oy=s.overflowY,ox=s.overflowX;
return ((oy==='auto'||oy==='scroll')&&e.scrollHeight>e.clientHeight)||((ox==='auto'||ox==='scroll')&&e.scrollWidth>e.clientWidth)}
var e=el;while(e&&!scrollable(e))e=e.parentElement||(e.getRootNode&&e.getRootNode().host)||null;
if(!e)e=document.scrollingElement||document.documentElement;
return {x:e.scrollLeft,y:e.scrollTop,maxX:Math.max(0,e.scrollWidth-e.clientWidth),maxY:Math.max(0,e.scrollHeight-e.clientHeight)}}`

// jsQuietStart starts recording DOM mutations of the document and returns
// the recorder (an object only our world holds). Waiting happens on our
// side: hidden tabs throttle page timers to once a second.
const jsQuietStart = `function(){var r={last:Date.now(),t0:Date.now()};
r.mo=new MutationObserver(function(){r.last=Date.now()});
r.mo.observe(document,{subtree:true,childList:true,attributes:true,characterData:true});return r}`

// jsQuietPoll returns how many ms have passed since the last mutation.
const jsQuietPoll = `function(){return Date.now()-this.last}`

// jsQuietStop stops a recorder.
const jsQuietStop = `function(){this.mo.disconnect();return true}`

// jsTextPresent reports whether the page's visible text contains needle
// (case-insensitive, whitespace folded), looking into open shadow roots and
// same-origin frames.
const jsTextPresent = `function(needle){
function fold(s){return String(s).replace(/\s+/g,' ').toLowerCase()}
var n=fold(needle).trim();if(!n)return true;
function scan(root,depth){if(depth>5||!root)return false;
var body=root.body||root;var t=body.innerText!==undefined?body.innerText:body.textContent;
if(t&&fold(t).indexOf(n)>=0)return true;
var all=(root.querySelectorAll?root:document).querySelectorAll('*');
for(var i=0;i<all.length;i++){var e=all[i];
if(e.shadowRoot){var parts=e.shadowRoot.querySelectorAll('*');for(var j=0;j<parts.length;j++){var p=parts[j];
if(p.childElementCount===0&&p.textContent&&fold(p.textContent).indexOf(n)>=0&&p.getClientRects().length)return true}
if(scan(e.shadowRoot,depth+1))return true}
if(e.tagName==='IFRAME'){try{if(scan(e.contentDocument,depth+1))return true}catch(x){}}}
return false}
return scan(document,0)}`

// jsQuery finds elements by CSS selector (looking into open shadow roots)
// or XPath. With i < 0 it returns the number of matches, else the i-th.
const jsQuery = `function(kind,sel,i){
var out=[];
if(kind==='xpath'){var r=document.evaluate(sel,document,null,XPathResult.ORDERED_NODE_SNAPSHOT_TYPE,null);
for(var k=0;k<r.snapshotLength;k++){var x=r.snapshotItem(k);if(x&&x.nodeType===1)out.push(x)}}
else{var seen=new Set();
(function visit(root){var m=root.querySelectorAll(sel);for(var k=0;k<m.length;k++)if(!seen.has(m[k])){seen.add(m[k]);out.push(m[k])}
var all=root.querySelectorAll('*');for(var j=0;j<all.length;j++)if(all[j].shadowRoot)visit(all[j].shadowRoot)})(document)}
if(i<0)return out.length;return out[i]||null}`

// jsDocument returns the document.
const jsDocument = `function(){return document}`

// jsVisible reports whether the element has a box and is not hidden by
// visibility, display or opacity.
const jsVisible = `function(){var el=this;if(!el.isConnected)return false;
if(el.checkVisibility&&!el.checkVisibility({opacityProperty:true,visibilityProperty:true}))return false;
var r=el.getBoundingClientRect();return r.width*r.height>=4}`

// jsReadyState returns the document's readyState.
const jsReadyState = `function(){return document.readyState}`

// jsClipArea returns the area of the element's box that ancestors with
// overflow other than visible leave showing (following containing blocks
// for absolute and fixed positioning, and crossing shadow roots).
const jsClipArea = `function(){var el=this,r=el.getBoundingClientRect();
var x1=r.left,y1=r.top,x2=r.right,y2=r.bottom,pos=getComputedStyle(el).position;
function up(n){return n.parentElement||(n.parentNode&&n.parentNode.host)||null}
for(var a=up(el);a&&a!==document.documentElement&&a!==document.body;a=up(a)){
if(pos==='fixed')break;var s=getComputedStyle(a);
if(pos==='absolute'&&s.position==='static'&&s.transform==='none')continue;
if(s.overflowX!=='visible'||s.overflowY!=='visible'){var b=a.getBoundingClientRect();
if(s.overflowX!=='visible'){x1=Math.max(x1,b.left);x2=Math.min(x2,b.right)}
if(s.overflowY!=='visible'){y1=Math.max(y1,b.top);y2=Math.min(y2,b.bottom)}}
pos=s.position}
return Math.max(0,x2-x1)*Math.max(0,y2-y1)}`

// jsValueIs compares the element's text with v without returning it (for
// fields holding a secret): exact, or equal with whitespace folded.
const jsValueIs = `function(v){if(v==null)v='';var el=this,x;if('value' in el&&(el.tagName==='INPUT'||el.tagName==='TEXTAREA'))x=String(el.value);
else if((` + jsEditable + `)(el))x=el.innerText.replace(/\n$/,'');else x=el.textContent||'';
function f(s){return s.replace(/\s+/g,' ').trim()}return x===v||f(x)===f(v)}`

// (An empty string argument is left out of the protocol message and arrives as undefined.)

// jsFocusedValueIs is jsValueIs for the deep active element.
const jsFocusedValueIs = `function(v){if(v==null)v='';var a=document.activeElement;
for(var i=0;i<20&&a;i++){if(a.shadowRoot&&a.shadowRoot.activeElement){a=a.shadowRoot.activeElement;continue}break}
if(!a)return v==='';var x='';if('value' in a&&(a.tagName==='INPUT'||a.tagName==='TEXTAREA'))x=String(a.value);
else if((` + jsEditable + `)(a))x=a.innerText.replace(/\n$/,'');
function f(s){return s.replace(/\s+/g,' ').trim()}return x===v||f(x)===f(v)}`
