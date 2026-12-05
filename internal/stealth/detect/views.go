package detect

// What the probe pages report, as JSON written into their own DOM.

type brand struct {
	Brand   string `json:"brand"`
	Version string `json:"version"`
}

type highEntropy struct {
	Architecture    string  `json:"architecture"`
	Bitness         string  `json:"bitness"`
	Model           string  `json:"model"`
	PlatformVersion string  `json:"platformVersion"`
	UAFullVersion   string  `json:"uaFullVersion"`
	FullVersionList []brand `json:"fullVersionList"`
}

type markers struct {
	Globals   []string `json:"globals"`
	DocProps  []string `json:"docProps"`
	RootAttrs []string `json:"rootAttrs"`
	Bindings  []string `json:"bindings"`
	Error     string   `json:"error"`
}

func (m *markers) empty() bool {
	return m == nil || len(m.Globals)+len(m.DocProps)+len(m.RootAttrs)+len(m.Bindings) == 0
}

// identityView is what one context (page, frame, worker, popup) reported.
type identityView struct {
	Error               string            `json:"error"`
	UA                  string            `json:"ua"`
	Platform            string            `json:"platform"`
	Language            string            `json:"language"`
	Languages           []string          `json:"languages"`
	HardwareConcurrency int               `json:"hardwareConcurrency"`
	DeviceMemory        float64           `json:"deviceMemory"`
	Webdriver           *bool             `json:"webdriver"`
	TZ                  string            `json:"tz"`
	Locale              string            `json:"locale"`
	NumberLocale        string            `json:"numberLocale"`
	OffsetJan           int               `json:"offsetJan"`
	OffsetJul           int               `json:"offsetJul"`
	IntlOffsetJan       *int              `json:"intlOffsetJan"`
	IntlOffsetJul       *int              `json:"intlOffsetJul"`
	Brands              []brand           `json:"brands"`
	Mobile              bool              `json:"mobile"`
	UAPlatform          string            `json:"uaPlatform"`
	High                *highEntropy      `json:"high"`
	HighError           string            `json:"highError"`
	Headers             map[string]string `json:"headers"`
	FetchError          string            `json:"fetchError"`
	// Geo is the screen and window (pages, frames and popups; not workers).
	Geo *geometry `json:"geo"`
	// Frames only.
	Nav     map[string]string `json:"nav"`
	Markers *markers          `json:"markers"`
	Chrome  string            `json:"chrome"`
}

type frameMessage struct {
	Tag   string        `json:"tag"`
	Data  *identityView `json:"data"`
	Error string        `json:"error"`
}

type quickView struct {
	UA         string   `json:"ua"`
	Webdriver  *bool    `json:"webdriver"`
	Languages  []string `json:"languages"`
	Platform   string   `json:"platform"`
	Brands     []brand  `json:"brands"`
	Chrome     string   `json:"chrome"`
	SameWindow bool     `json:"sameWindow"`
	TZ         string   `json:"tz"`
	Win        []int    `json:"win"`
	Error      string   `json:"error"`
}

type envView struct {
	Error  string `json:"error"`
	Screen *struct {
		Width       int `json:"width"`
		Height      int `json:"height"`
		AvailWidth  int `json:"availWidth"`
		AvailHeight int `json:"availHeight"`
		AvailLeft   int `json:"availLeft"`
		AvailTop    int `json:"availTop"`
		ColorDepth  int `json:"colorDepth"`
		PixelDepth  int `json:"pixelDepth"`
	} `json:"screen"`
	Window *struct {
		InnerWidth  int     `json:"innerWidth"`
		InnerHeight int     `json:"innerHeight"`
		OuterWidth  int     `json:"outerWidth"`
		OuterHeight int     `json:"outerHeight"`
		ScreenX     int     `json:"screenX"`
		ScreenY     int     `json:"screenY"`
		DPR         float64 `json:"dpr"`
	} `json:"window"`
	Media struct {
		DeviceWidth    bool `json:"deviceWidth"`
		DeviceHeight   bool `json:"deviceHeight"`
		PointerFine    bool `json:"pointerFine"`
		AnyPointerFine bool `json:"anyPointerFine"`
		PointerNone    bool `json:"pointerNone"`
		Hover          bool `json:"hover"`
	} `json:"media"`
	Plugins struct {
		Length           int      `json:"length"`
		Names            []string `json:"names"`
		MimeTypes        int      `json:"mimeTypes"`
		PDFViewerEnabled bool     `json:"pdfViewerEnabled"`
		PluginArray      string   `json:"pluginArray"`
	} `json:"plugins"`
	Chrome struct {
		Type      string   `json:"type"`
		Keys      []string `json:"keys"`
		App       string   `json:"app"`
		CSI       string   `json:"csi"`
		LoadTimes string   `json:"loadTimes"`
	} `json:"chrome"`
	MaxTouchPoints int `json:"maxTouchPoints"`
	Connection     *struct {
		RTT           float64 `json:"rtt"`
		Downlink      float64 `json:"downlink"`
		EffectiveType string  `json:"effectiveType"`
	} `json:"connection"`
	Notification     string   `json:"notification"`
	NavigatorOwn     []string `json:"navigatorOwn"`
	WebdriverOnProto bool     `json:"webdriverOnProto"`
	WebGL            struct {
		Available bool   `json:"available"`
		Vendor    string `json:"vendor"`
		Renderer  string `json:"renderer"`
		Error     string `json:"error"`
	} `json:"webgl"`
	Native struct {
		NonNative []string `json:"nonNative"`
	} `json:"native"`
}

// pageResult is the probe page's #result.
type pageResult struct {
	Done          bool     `json:"done"`
	Errors        []string `json:"errors"`
	PopupBlocking struct {
		Blocked bool   `json:"blocked"`
		Error   string `json:"error"`
	} `json:"popupBlocking"`
	CSP struct {
		EvalAllowed bool   `json:"evalAllowed"`
		Error       string `json:"error"`
	} `json:"csp"`
	Navigation struct {
		NextHopProtocol string  `json:"nextHopProtocol"`
		TransferSize    float64 `json:"transferSize"`
		Type            string  `json:"type"`
		Missing         bool    `json:"missing"`
		Error           string  `json:"error"`
	} `json:"navigation"`
	Env          envView           `json:"env"`
	Page         identityView      `json:"page"`
	Nav          map[string]string `json:"nav"`
	Markers      markers           `json:"markers"`
	BlankFrame   quickView         `json:"blankFrame"`
	Notification struct {
		Permission string `json:"permission"`
		State      string `json:"state"`
		Missing    bool   `json:"missing"`
		Error      string `json:"error"`
	} `json:"notification"`
	IPC struct {
		Last  string `json:"last"`
		Threw int    `json:"threw"`
		Error string `json:"error"`
	} `json:"ipc"`
	Worker     identityView  `json:"worker"`
	Shared     identityView  `json:"shared"`
	SW         identityView  `json:"sw"`
	SameFrame  *frameMessage `json:"sameFrame"`
	CrossFrame *frameMessage `json:"crossFrame"`
	Partition  *struct {
		Seen  *string `json:"seen"`
		Error string  `json:"error"`
	} `json:"partition"`
	PartitionToken string `json:"partitionToken"`
}

type rtResult struct {
	StackGetter int `json:"stackGetter"`
	NameReads   int `json:"nameReads"`
	Prepare     int `json:"prepare"`
}

// liveView is the probe page's #live, rewritten a few times a second.
type liveView struct {
	Seq int `json:"seq"`
	RT  struct {
		Checks int       `json:"checks"`
		Hits   int       `json:"hits"`
		First  *rtResult `json:"first"`
		Last   *rtResult `json:"last"`
	} `json:"rt"`
	HookCalls    map[string]int `json:"hookCalls"`
	Hooked       []string       `json:"hooked"`
	Stacks       []string       `json:"stacks"`
	Added        []string       `json:"added"`
	Markers      markers        `json:"markers"`
	EarlyMarkers markers        `json:"earlyMarkers"`
	Early        struct {
		UA        string   `json:"ua"`
		Webdriver *bool    `json:"webdriver"`
		Brands    []string `json:"brands"`
	} `json:"early"`
	Events int   `json:"events"`
	Win    []int `json:"win"`
}

// event is one input event the page recorded.
type event struct {
	Type      string  `json:"t"`
	Trusted   bool    `json:"tr"`
	TS        float64 `json:"ts"`
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	SX        float64 `json:"sx"`
	SY        float64 `json:"sy"`
	MX        float64 `json:"mx"`
	MY        float64 `json:"my"`
	Button    int     `json:"b"`
	Buttons   int     `json:"bs"`
	Detail    int     `json:"d"`
	PType     string  `json:"pt"`
	PointerID int     `json:"pid"`
	Pressure  float64 `json:"pr"`
	Key       string  `json:"k"`
	Code      string  `json:"c"`
	KeyCode   int     `json:"kc"`
	Repeat    bool    `json:"rep"`
	Target    string  `json:"tg"`
}

// popupResult is what a popup or new tab reported (its own #result, or
// its message to the opener).
type popupResult struct {
	Via       string        `json:"via"`
	First     quickView     `json:"first"`
	Data      *identityView `json:"data"`
	HasOpener bool          `json:"hasOpener"`
	Markers   *markers      `json:"markers"`
	Error     string        `json:"error"`
}

type extraView struct {
	Popups     []popupResult `json:"popups"`
	OpenerView *quickView    `json:"openerView"`
}
