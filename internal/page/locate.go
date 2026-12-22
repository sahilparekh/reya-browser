package page

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// ResolvedTarget is an element an action resolved its target to, reported to a target sink.
type ResolvedTarget struct {
	// Desc is the short description actions report (`@e7 button "Sign in"`).
	Desc string
	// Ref is the element's @ref when it has one; Role and Name come from the accessibility
	// tree the ref registry already holds (no extra call to the browser).
	Ref, Role, Name string

	// raw is what the page told about the element, unmasked: nil when it could not be read in
	// time. Bundle turns it into the locator bundle, masking first.
	raw *rawLocators
	// shown is the page's own output masker (Options.Mask), which knows the tab the text came
	// from: Bundle passes every value through it before the caller's mask.
	shown func(string) string
}

type targetSinkKey struct{}

// WithTargetSink returns a context whose actions report every element they resolve to sink.
// Reading what a locator bundle needs costs one call into our isolated world per element,
// bounded by locateTimeout and by limits inside the page script; actions run without a sink (or
// with a nil one) do no such work.
func WithTargetSink(ctx context.Context, sink func(ResolvedTarget)) context.Context {
	return context.WithValue(ctx, targetSinkKey{}, sink)
}

func targetSink(ctx context.Context) func(ResolvedTarget) {
	f, _ := ctx.Value(targetSinkKey{}).(func(ResolvedTarget))
	return f
}

type passwordSinkKey struct{}

// WithPasswordSink returns a context whose actions report to sink every text they are asked to
// put into a password field, as the agent sent it (placeholders unexpanded), once the field is
// known and before anything is typed: a call that fails later has reported it too.
func WithPasswordSink(ctx context.Context, sink func(text string)) context.Context {
	return context.WithValue(ctx, passwordSinkKey{}, sink)
}

// reportPassword gives the password sink of ctx, if any, a text meant for the field f, when f
// is a password field: as it was sent, and as the field will hold it when that differs.
func reportPassword(ctx context.Context, f field, text string) {
	sink, _ := ctx.Value(passwordSinkKey{}).(func(string))
	if sink == nil || f.Type != "password" || text == "" {
		return
	}
	sink(text)
	if v := sensitiveValue(f, text); v != text {
		sink(v)
	}
}

// locateTimeout bounds the wait for one element's locator data: a page that answers slowly gets
// an entry without a bundle rather than a slower action. The script bounds its own work too.
const locateTimeout = 300 * time.Millisecond

// reportTarget gives the target sink of ctx, if any, the element h.
func (p *Page) reportTarget(ctx context.Context, h *handle) {
	sink := targetSink(ctx)
	if sink == nil || h == nil {
		return
	}
	t := ResolvedTarget{Desc: h.desc(), Role: h.role, Name: h.name, shown: p.o.Mask}
	if h.ref > 0 {
		t.Ref = snapshot.RefLabel(h.ref)
	}
	if h.obj != "" {
		lctx, cancel := context.WithTimeout(ctx, locateTimeout)
		res, err := p.callOnRaw(lctx, h.sess, h.obj, jsLocators, nil, true)
		cancel()
		if err == nil && res != nil && len(res.Value) > 0 {
			var raw rawLocators
			if json.Unmarshal(res.Value, &raw) == nil && raw.Tag != "" {
				t.raw = &raw
			}
		}
	}
	sink(t)
}

// rawLocators is what jsLocators returns: attribute values and text as the page has them, whole
// and never normalised, so the masker sees them as they are (a value or a text longer than the
// script's cap is left out, not cut: a cut made in the page could leave the start of a secret
// that masking, which knows whole values only, would not recognise); and the decisions the
// script made in the page (which ancestors a CSS path needs, what matched exactly one element).
type rawLocators struct {
	Tag         string     `json:"tag"`
	TestID      *attrValue `json:"testid"`
	Label       string     `json:"label"`
	AriaLabel   string     `json:"aria_label"`
	Placeholder string     `json:"placeholder"`
	NameAttr    string     `json:"name_attr"`
	Type        string     `json:"type"`
	Text        string     `json:"text"`
	CSS         []cssStep  `json:"css"`
	CSSUnique   bool       `json:"css_unique"`
	XPath       *rawXPath  `json:"xpath"`
	TextUnique  *bool      `json:"text_unique"`
	Shadow      []hostStep `json:"shadow"`
	Frame       *rawFrame  `json:"frame"`
	BBox        []float64  `json:"bbox_pct"`
}

type attrValue struct {
	Attr  string `json:"attr"`
	Value string `json:"value"`
}

// cssStep is one element of a CSS path, outermost first.
type cssStep struct {
	Tag  string     `json:"tag"`
	ID   string     `json:"id"`
	Test *attrValue `json:"test"`
	Name string     `json:"name"`
	Aria string     `json:"aria"`
	Type string     `json:"type"`
	Nth  int        `json:"nth"`
}

// rawXPath is the XPath the script checked: by test id, id, name or text (Value), or a path of
// positions under an anchor id.
type rawXPath struct {
	Kind   string      `json:"kind"`
	Attr   string      `json:"attr"`
	Value  string      `json:"value"`
	Tag    string      `json:"tag"`
	Anchor string      `json:"anchor"`
	Rel    bool        `json:"rel"`
	Parts  []xpathPart `json:"parts"`
	Unique bool        `json:"unique"`
}

type xpathPart struct {
	Tag string `json:"tag"`
	Idx int    `json:"idx"`
}

type hostStep struct {
	Tag string `json:"tag"`
	ID  string `json:"id"`
}

type rawFrame struct {
	URL   string `json:"url"`
	ID    string `json:"id"`
	Title string `json:"title"`
	Name  string `json:"name"`
}

// Limits of the bundle's text fields, in characters, after masking.
const (
	bundleText  = 80
	bundleValue = 120
	bundleURL   = 300
	bundleAria  = 60
)

// Bundle returns the element's locator bundle as JSON, or nil when the page did not answer in
// time. Every value the page gave is masked whole by mask first; only then is text normalised and
// cut (the cut marked with "…"), and selectors are built from the masked values: an attribute
// whose value the masker changed yields no selector. The bundle never holds a field's value.
func (t ResolvedTarget) Bundle(mask func(string) string) json.RawMessage {
	r := t.raw
	if r == nil {
		return nil
	}
	if mask == nil {
		mask = func(s string) string { return s }
	}
	if shown := t.shown; shown != nil {
		// The text is the tab's: it is shown as that tab's text may be (labelled, or withheld
		// when a stored value is found outside its secret's own sites), then masked as asked.
		inner := mask
		mask = func(s string) string { return inner(shown(s)) }
	}
	// clean masks v, then normalises its white space and cuts it to n characters.
	clean := func(v string, n int) string {
		if v == "" {
			return ""
		}
		return cutRunes(strings.Join(strings.Fields(mask(v)), " "), n)
	}
	// exact is v when the masker leaves it as it is (so it is no secret), else "".
	exact := func(v string) string {
		if v == "" || strings.HasSuffix(v, "…") || mask(v) != v {
			return ""
		}
		return v
	}
	out := map[string]any{"tag": r.Tag}
	if r.TestID != nil {
		out["testid"] = map[string]string{"attr": r.TestID.Attr, "value": clean(r.TestID.Value, bundleValue)}
	}
	for k, v := range map[string]string{"label": r.Label, "aria_label": r.AriaLabel, "placeholder": r.Placeholder,
		"name_attr": r.NameAttr, "type": r.Type, "text": r.Text} {
		if c := clean(v, bundleText); c != "" {
			out[k] = c
		}
	}
	unique := map[string]bool{}
	if css, whole := buildCSS(r.CSS, exact); css != "" {
		out["css"] = css
		unique["css"] = whole && r.CSSUnique
	}
	if x := buildXPath(r.XPath, exact); x != "" {
		out["xpath"] = x
		unique["xpath"] = r.XPath.Unique
	}
	if r.TextUnique != nil {
		unique["text"] = *r.TextUnique
	}
	out["unique"] = unique
	if len(r.Shadow) > 0 {
		hosts := make([]string, 0, len(r.Shadow))
		for _, h := range r.Shadow {
			s := h.Tag
			if id := exact(h.ID); id != "" {
				s += "#" + cssEscape(id)
			}
			hosts = append(hosts, s)
		}
		out["shadow"] = hosts
	}
	if f := r.Frame; f != nil {
		fr := map[string]string{"url": clean(f.URL, bundleURL)}
		switch {
		case exact(f.ID) != "":
			fr["css"] = "#" + cssEscape(f.ID)
		case exact(f.Title) != "":
			fr["css"] = "iframe[title=" + cssQuote(f.Title) + "]"
		case exact(f.Name) != "":
			fr["css"] = "iframe[name=" + cssQuote(f.Name) + "]"
		default:
			fr["css"] = "iframe"
		}
		out["frame"] = []map[string]string{fr}
	}
	if len(r.BBox) == 4 {
		out["bbox_pct"] = r.BBox
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return b
}

// buildCSS builds the CSS path from its steps; whole is false when a value the masker changed
// made a step fall back to a weaker form (so the page's uniqueness check no longer applies).
func buildCSS(steps []cssStep, exact func(string) string) (css string, whole bool) {
	whole = true
	parts := make([]string, 0, len(steps))
	for _, st := range steps {
		s, ok := cssStepString(st, exact)
		if !ok {
			whole = false
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " > "), whole
}

// cssStepString renders one step as the page script chose it: the element's id, else a test id,
// name or label attribute, else its tag (and type) with its place among its siblings. ok is
// false when the chosen form used a value the masker changed.
func cssStepString(st cssStep, exact func(string) string) (string, bool) {
	tag := st.Tag
	if tag == "" {
		return "*", false
	}
	switch {
	case st.ID != "":
		if v := exact(st.ID); v != "" {
			return "#" + cssEscape(v), true
		}
	case st.Test != nil:
		if v := exact(st.Test.Value); v != "" {
			return tag + "[" + st.Test.Attr + "=" + cssQuote(v) + "]", true
		}
	case st.Name != "":
		if v := exact(st.Name); v != "" {
			return tag + "[name=" + cssQuote(v) + "]", true
		}
	case st.Aria != "":
		if v := exact(st.Aria); v != "" {
			return tag + "[aria-label=" + cssQuote(v) + "]", true
		}
	default:
		s := tag
		if v := exact(st.Type); v != "" {
			s += "[type=" + cssQuote(v) + "]"
		}
		if st.Nth > 0 {
			s += ":nth-of-type(" + strconv.Itoa(st.Nth) + ")"
		}
		return s, true
	}
	s := tag
	if st.Nth > 0 {
		s += ":nth-of-type(" + strconv.Itoa(st.Nth) + ")"
	}
	return s, false
}

// buildXPath renders the XPath the page script checked, or "" when its value is one the masker
// changed.
func buildXPath(x *rawXPath, exact func(string) string) string {
	if x == nil {
		return ""
	}
	switch x.Kind {
	case "testid":
		if v := exact(x.Value); v != "" {
			return "//*[@" + x.Attr + "=" + xpathQuote(v) + "]"
		}
	case "id":
		if v := exact(x.Value); v != "" {
			return "//*[@id=" + xpathQuote(v) + "]"
		}
	case "name":
		if v := exact(x.Value); v != "" {
			return "//" + x.Tag + "[@name=" + xpathQuote(v) + "]"
		}
	case "text":
		if v := exact(x.Value); v != "" {
			return "//" + x.Tag + "[normalize-space()=" + xpathQuote(strings.Join(strings.Fields(v), " ")) + "]"
		}
	case "path":
		prefix := "/"
		switch {
		case x.Anchor != "":
			v := exact(x.Anchor)
			if v == "" {
				return ""
			}
			prefix = "//*[@id=" + xpathQuote(v) + "]/"
		case x.Rel:
			prefix = "//"
		}
		parts := make([]string, 0, len(x.Parts))
		for _, p := range x.Parts {
			if !xpathTag.MatchString(p.Tag) {
				return ""
			}
			parts = append(parts, p.Tag+"["+strconv.Itoa(p.Idx)+"]")
		}
		return prefix + strings.Join(parts, "/")
	}
	return ""
}

// xpathTag is an element name a path step may use as it is.
var xpathTag = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// cssEscape escapes an identifier as CSS.escape does.
func cssEscape(s string) string {
	var b strings.Builder
	for i, r := range s {
		switch {
		case r == 0:
			b.WriteRune('\uFFFD')
		case r >= 1 && r <= 0x1f || r == 0x7f,
			i == 0 && r >= '0' && r <= '9',
			i == 1 && r >= '0' && r <= '9' && s[0] == '-':
			b.WriteString("\\" + strconv.FormatInt(int64(r), 16) + " ")
		case i == 0 && r == '-' && len(s) == 1:
			b.WriteString("\\-")
		case r >= 0x80 || r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		default:
			b.WriteString("\\" + string(r))
		}
	}
	return b.String()
}

// cssQuote quotes an attribute value for a CSS selector.
func cssQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\a `).Replace(s) + `"`
}

// xpathQuote quotes a string for XPath 1.0 (which has no escapes).
func xpathQuote(s string) string {
	if !strings.Contains(s, "'") {
		return "'" + s + "'"
	}
	if !strings.Contains(s, `"`) {
		return `"` + s + `"`
	}
	parts := strings.Split(s, "'")
	for i, p := range parts {
		parts[i] = "'" + p + "'"
	}
	return "concat(" + strings.Join(parts, `,"'",`) + ")"
}

// cutRunes cuts s to n characters, marking the cut with "…".
func cutRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// jsLocators reads what a locator bundle needs about this element. It runs in our isolated world
// and only reads: attributes, text (never of an editable field, nor the text inside a text area,
// an editable element or an element with a text box's role that the element or its label
// contains), the element's place in the tree and its box. It never returns what a field holds,
// and reads it only to leave out an aria-label or a placeholder of the field that repeats it. It
// never changes the page. Values are returned as the page has them, whole: one longer than CAP
// characters is left out, never cut. The Go side masks them before anything else.
// Its work is bounded: text is read node by node up to a limit (never a whole large subtree),
// loops over siblings and same-tag elements are capped, and it stops early when its time budget
// is spent.
const jsLocators = `function(){
const t0=performance.now(),BUDGET=25,late=()=>performance.now()-t0>BUDGET;
const el=this,doc=el.ownerDocument,win=doc.defaultView||window;
const CAP=2000;
const R=s=>{s=s==null?'':String(s);return s.length>CAP?'':s;};
const GEN=/\d{3,}|[a-f0-9]{8,}|^:r|^\d/i;
const TEST=['data-testid','data-test','data-qa','data-cy'];
const N=s=>s.replace(/\s+/g,' ').trim();
const BOX='[role~="textbox"],[role~="searchbox"]';
const ED=` + jsEditable + `;
const NOTEXT={checkbox:1,radio:1,button:1,submit:1,reset:1,file:1,image:1,range:1,color:1,hidden:1};
const text=(n,max,nodes)=>{let s='',k=0;const w=doc.createTreeWalker(n,4);let x;
 while((x=w.nextNode())){if(++k>nodes)return{s:s,cut:true};const pe=x.parentElement;
  if(pe&&(pe.tagName==='TEXTAREA'||ED(pe)||pe.closest(BOX)))continue;const v=x.nodeValue||'';
  if(s.length+v.length>max)return{s:s+v.slice(0,max-s.length),cut:true};s+=v}
 return{s:s,cut:false}};
const esc=s=>(win.CSS&&win.CSS.escape)?win.CSS.escape(s):String(s).replace(/[^\w-]/g,'\\$&');
const aq=s=>'"'+String(s).replace(/["\\]/g,'\\$&').replace(/\n/g,'\\a ')+'"';
const tag=el.tagName.toLowerCase();
const root=el.getRootNode?el.getRootNode():doc;
const scope=root&&root.querySelectorAll?root:doc;
const count=s=>{try{return scope.querySelectorAll(s).length}catch(e){return -1}};
const out={tag:tag};
for(const a of TEST){const v=el.getAttribute(a);if(v){out.testid={attr:a,value:R(v)};break}}
const box=ED(el)||el.matches(BOX);
const editable=box||tag==='input'||tag==='textarea'||tag==='select';
let held='';
try{held=N(String(tag==='textarea'||(tag==='input'&&!NOTEXT[(el.getAttribute('type')||'').toLowerCase()])?el.value:box?el.textContent:''))}catch(e){}
const rep=v=>held.length>=4&&N(v).indexOf(held)>=0;
try{if(el.labels&&el.labels.length){const l=text(el.labels[0],CAP,500);out.label=l.cut?'':l.s}}catch(e){}
const al=el.getAttribute('aria-label');if(al&&!rep(al))out.aria_label=R(al);
const ph=el.getAttribute('placeholder');if(ph&&!rep(ph))out.placeholder=R(ph);
const nm=el.getAttribute('name');if(nm)out.name_attr=R(nm);
const ty=el.getAttribute('type');if(ty)out.type=R(ty);
let own=null;
if(!editable){own=text(el,CAP,2000);out.text=own.cut?'':own.s}
const step=n=>{const t=n.tagName.toLowerCase(),st={tag:t};let sel=null;
 const id=n.getAttribute('id');if(id&&!GEN.test(id)&&id.length<=CAP){st.id=id;sel='#'+esc(id)}
 if(!sel)for(const a of TEST){const v=n.getAttribute(a);if(v&&v.length<=CAP){st.test={attr:a,value:v};sel=t+'['+a+'='+aq(v)+']';break}}
 const anchor=!!sel;
 if(!sel){const v=n.getAttribute('name');if(v&&v.length<=CAP){st.name=v;sel=t+'[name='+aq(v)+']'}}
 if(!sel){const v=n.getAttribute('aria-label');if(v&&v.length<=60&&!(n===el&&rep(v))){st.aria=v;sel=t+'[aria-label='+aq(v)+']'}}
 if(!sel){sel=t;const v=n.getAttribute('type');if(v&&v.length<=30&&(t==='input'||t==='button')){st.type=v;sel+='[type='+aq(v)+']'}
  const p=n.parentElement;if(p&&p.children.length<=5000){let i=0,k=0;for(const c of p.children){if(c.tagName===n.tagName){k++;if(c===n)i=k}}if(k>1){st.nth=i;sel+=':nth-of-type('+i+')'}}}
 return{st:st,sel:sel,anchor:anchor}};
const steps=[];let css='',n=el;
for(let d=0;n&&n.nodeType===1&&d<5;d++){const s=step(n);steps.unshift(s.st);css=css?s.sel+' > '+css:s.sel;if(s.anchor||count(css)===1||late())break;n=n.parentElement}
out.css=steps;out.css_unique=count(css)===1;
if(root===doc)try{
 const xq=v=>v.indexOf("'")<0?"'"+v+"'":v.indexOf('"')<0?'"'+v+'"':'concat('+v.split("'").map(x=>"'"+x+"'").join(',"\'",')+')';
 const xid=el.getAttribute('id');let x=null,xp='';
 if(out.testid&&out.testid.value.length<120){x={kind:'testid',attr:out.testid.attr,value:out.testid.value};xp='//*[@'+x.attr+'='+xq(x.value)+']'}
 else if(xid&&!GEN.test(xid)&&xid.length<=CAP){x={kind:'id',value:xid};xp='//*[@id='+xq(xid)+']'}
 else if(nm&&nm.length<=CAP){x={kind:'name',tag:tag,value:nm};xp='//'+tag+'[@name='+xq(nm)+']'}
 else if(own&&!own.cut&&N(own.s)&&N(own.s).length<=40){x={kind:'text',tag:tag,value:own.s};xp='//'+tag+'[normalize-space()='+xq(N(own.s))+']'}
 else{const parts=[];let m=el,anchor='';
  for(let d=0;m&&m.nodeType===1&&d<6;d++){const mid=m.getAttribute('id');if(mid&&!GEN.test(mid)&&mid.length<=CAP){anchor=mid;break}
   let i=1,k=0;for(let s=m.previousElementSibling;s&&k<5000;s=s.previousElementSibling,k++)if(s.tagName===m.tagName)i++;
   parts.unshift({tag:m.tagName.toLowerCase(),idx:i});m=m.parentElement}
  const rel=!anchor&&!!(m&&m.nodeType===1);
  x={kind:'path',anchor:anchor,rel:rel,parts:parts};
  xp=(anchor?'//*[@id='+xq(anchor)+']/':rel?'//':'/')+parts.map(p=>p.tag+'['+p.idx+']').join('/')}
 if(x){try{x.unique=doc.evaluate(xp,doc,null,7,null).snapshotLength===1}catch(e){x.unique=false}out.xpath=x}
}catch(e){}
if(own&&!own.cut)try{const want=N(own.s).slice(0,80);
 if(want){const all=scope.getElementsByTagName?scope.getElementsByTagName(tag):scope.querySelectorAll(tag);let k=0,seen=0,chars=0,done=true;
  for(const c of all){if(++seen>300||chars>50000||late()){done=false;break}const ct=text(c,200,200);chars+=ct.s.length;if(N(ct.s).slice(0,80)===want&&++k>1)break}
  if(done||k>1)out.text_unique=k===1}}catch(e){}
const sh=[];let r=root,g=0;
while(r&&r.host&&g++<10){const h=r.host,hid=h.getAttribute('id');sh.unshift({tag:h.tagName.toLowerCase(),id:hid&&!GEN.test(hid)?R(hid):''});r=h.getRootNode()}
if(sh.length)out.shadow=sh;
try{if(win!==win.top){const f={url:R(win.location.href)};
 try{const fe=win.frameElement;if(fe){const fi=fe.getAttribute('id');if(fi&&!GEN.test(fi))f.id=R(fi);f.title=R(fe.getAttribute('title'));f.name=R(fe.getAttribute('name'))}}catch(e){}
 out.frame=f}}catch(e){}
const b=el.getBoundingClientRect(),vw=win.innerWidth||1,vh=win.innerHeight||1,r4=x=>Math.round(x*1000)/1000;
out.bbox_pct=[r4(b.left/vw),r4(b.top/vh),r4(b.width/vw),r4(b.height/vh)];
return out}`
