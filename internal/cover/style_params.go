package cover

// Batch 8: cover style parameters (schema-driven), global default with
// per-library override. Pointer fields distinguish unset (inherit)
// from explicit values. Preview cache keys hash the effective params.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
)

// Params is the extended cover style parameter set.
type Params struct {
	Layout        *string  `json:"layout,omitempty"` // grid2|grid3|single|golden
	ShowText      *bool    `json:"showText,omitempty"`
	Text          *string  `json:"text,omitempty"`
	FontSize      *int     `json:"fontSize,omitempty"`    // px at 600x900
	FontWeight    *int     `json:"fontWeight,omitempty"`  // 100-900
	TextColor     *string  `json:"textColor,omitempty"`   // #rrggbb
	StrokeColor   *string  `json:"strokeColor,omitempty"` // #rrggbb
	StrokeWidth   *int     `json:"strokeWidth,omitempty"` // 0-12
	Shadow        *bool    `json:"shadow,omitempty"`
	Align         *string  `json:"align,omitempty"`        // left|center|right
	Vertical      *string  `json:"vertical,omitempty"`     // top|middle|bottom
	Padding       *int     `json:"padding,omitempty"`      // 0-120
	CornerRadius  *int     `json:"cornerRadius,omitempty"` // 0-80
	Gap           *int     `json:"gap,omitempty"`          // 0-40
	Background    *string  `json:"background,omitempty"`   // #rrggbb or transparent
	Overlay       *string  `json:"overlay,omitempty"`      // none|gradient|solid
	OverlayAlpha  *float64 `json:"overlayAlpha,omitempty"` // 0-1
	Blur          *int     `json:"blur,omitempty"`         // 0-40
	Brightness    *float64 `json:"brightness,omitempty"`   // 0.5-1.5
	Contrast      *float64 `json:"contrast,omitempty"`     // 0.5-1.5
	Saturation    *float64 `json:"saturation,omitempty"`   // 0-2
	Animated      *bool    `json:"animated,omitempty"`
	Format        *string  `json:"format,omitempty"`  // jpeg|webp|png
	Quality       *int     `json:"quality,omitempty"` // 40-100
	Width         *int     `json:"width,omitempty"`   // 300-1200
	Height        *int     `json:"height,omitempty"`  // 450-1800
	ShowCount     *bool    `json:"showCount,omitempty"`
	CountTemplate *string  `json:"countTemplate,omitempty"` // e.g. "{count} 部"
	Mode          *string  `json:"mode,omitempty"`          // static|anim|slideshow
	Sort          *string  `json:"sort,omitempty"`          // rating|year|random
	Posters       *int     `json:"posters,omitempty"`       // 1-16
	Angle         *float64 `json:"angle,omitempty"`         // -30..30 deg text tilt
	Cols          *int     `json:"cols,omitempty"`          // 0=auto,1-6
	FontFamily    *string  `json:"fontFamily,omitempty"`    // font library name, ""=default
	Subtitle      *string  `json:"subtitle,omitempty"`      // per-library subtitle line (Nova)
}

var hexColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

func enumErr(name, v string, allowed ...string) error {
	for _, a := range allowed {
		if v == a {
			return nil
		}
	}
	return fmt.Errorf("%s: invalid value %q", name, v)
}

func rangeErr(name string, v, lo, hi int) error {
	if v < lo || v > hi {
		return fmt.Errorf("%s: %d out of range %d-%d", name, v, lo, hi)
	}
	return nil
}

func frangeErr(name string, v, lo, hi float64) error {
	if v < lo || v > hi {
		return fmt.Errorf("%s: %v out of range %v-%v", name, v, lo, hi)
	}
	return nil
}

// Validate checks set fields only.
func (p Params) Validate() error {
	if p.Layout != nil {
		if err := enumErr("layout", *p.Layout, "grid2", "grid3", "single", "golden"); err != nil {
			return err
		}
	}
	if p.Align != nil {
		if err := enumErr("align", *p.Align, "left", "center", "right"); err != nil {
			return err
		}
	}
	if p.Vertical != nil {
		if err := enumErr("vertical", *p.Vertical, "top", "middle", "bottom"); err != nil {
			return err
		}
	}
	if p.Overlay != nil {
		if err := enumErr("overlay", *p.Overlay, "none", "gradient", "solid"); err != nil {
			return err
		}
	}
	if p.Mode != nil {
		if err := enumErr("mode", *p.Mode, "static", "anim", "slideshow"); err != nil {
			return err
		}
	}
	if p.Sort != nil {
		if err := enumErr("sort", *p.Sort, "rating", "year", "random"); err != nil {
			return err
		}
	}
	if p.Format != nil {
		if err := enumErr("format", *p.Format, "jpeg", "webp", "png"); err != nil {
			return err
		}
	}
	for name, c := range map[string]*string{"textColor": p.TextColor, "strokeColor": p.StrokeColor} {
		if c != nil && !hexColor.MatchString(*c) {
			return fmt.Errorf("%s: must be #rrggbb", name)
		}
	}
	if p.Background != nil && *p.Background != "transparent" && !hexColor.MatchString(*p.Background) {
		return fmt.Errorf("background: must be #rrggbb or transparent")
	}
	ints := []struct {
		name   string
		v      *int
		lo, hi int
	}{
		{"fontSize", p.FontSize, 12, 160}, {"fontWeight", p.FontWeight, 100, 900},
		{"strokeWidth", p.StrokeWidth, 0, 12}, {"padding", p.Padding, 0, 120},
		{"cornerRadius", p.CornerRadius, 0, 80}, {"gap", p.Gap, 0, 40},
		{"blur", p.Blur, 0, 40}, {"quality", p.Quality, 40, 100},
		{"width", p.Width, 300, 1200}, {"height", p.Height, 450, 1800},
		{"posters", p.Posters, 1, 16}, {"cols", p.Cols, 0, 6},
	}
	for _, f := range ints {
		if f.v != nil {
			if err := rangeErr(f.name, *f.v, f.lo, f.hi); err != nil {
				return err
			}
		}
	}
	floats := []struct {
		name   string
		v      *float64
		lo, hi float64
	}{
		{"overlayAlpha", p.OverlayAlpha, 0, 1}, {"angle", p.Angle, -30, 30}, {"brightness", p.Brightness, 0.5, 1.5},
		{"contrast", p.Contrast, 0.5, 1.5}, {"saturation", p.Saturation, 0, 2},
	}
	for _, f := range floats {
		if f.v != nil {
			if err := frangeErr(f.name, *f.v, f.lo, f.hi); err != nil {
				return err
			}
		}
	}
	if p.Subtitle != nil && len([]rune(*p.Subtitle)) > 64 {
		return fmt.Errorf("subtitle: too long (max 64)")
	}
	if p.Text != nil && len(*p.Text) > 200 {
		return fmt.Errorf("text: too long")
	}
	return nil
}

// DefaultParams is the builtin layer (600x900, grid2, webp).
func DefaultParams() Params {
	s := func(v string) *string { return &v }
	i := func(v int) *int { return &v }
	b := func(v bool) *bool { return &v }
	f := func(v float64) *float64 { return &v }
	return Params{
		Layout: s("grid2"), ShowText: b(true), FontSize: i(64), FontWeight: i(700),
		TextColor: s("#ffffff"), StrokeColor: s("#000000"), StrokeWidth: i(0),
		Shadow: b(true), Align: s("center"), Vertical: s("bottom"), Padding: i(36),
		CornerRadius: i(0), Gap: i(4), Background: s("#101418"), Overlay: s("gradient"),
		OverlayAlpha: f(0.55), Blur: i(0), Brightness: f(1), Contrast: f(1),
		Saturation: f(1), Animated: b(false), Format: s("webp"), Quality: i(85),
		Width: i(600), Height: i(900), ShowCount: b(false), CountTemplate: s("{count}"), Mode: s("static"),
		Sort: s("rating"), Posters: i(4), Angle: f(0), Cols: i(0), FontFamily: s(""), Subtitle: s(""),
	}
}

// MergeParams overlays override onto base (set fields win).
func MergeParams(base, override Params) Params {
	out := base
	bb, _ := json.Marshal(override)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(bb, &m)
	ob, _ := json.Marshal(out)
	var om map[string]json.RawMessage
	_ = json.Unmarshal(ob, &om)
	for k, v := range m {
		om[k] = v
	}
	merged, _ := json.Marshal(om)
	_ = json.Unmarshal(merged, &out)
	return out
}

// EffectiveParams resolves builtin -> global -> library override.
func EffectiveParams(global, library Params) Params {
	return MergeParams(MergeParams(DefaultParams(), global), library)
}

// Hash is the preview/final cache key for effective params.
func (p Params) Hash() string {
	b, _ := json.Marshal(p)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// Field is one schema-registry entry driving the cover page form.
type Field struct {
	Key     string   `json:"key"`
	Label   string   `json:"label"`
	Group   string   `json:"group"`
	Type    string   `json:"type"` // enum|bool|int|float|string|color
	Options []string `json:"options,omitempty"`
	Min     *float64 `json:"min,omitempty"`
	Max     *float64 `json:"max,omitempty"`
	Default any      `json:"default"`
}

func fp(v float64) *float64 { return &v }

// Schema returns the 35-field registry (batch 8 spec) with defaults
// taken from DefaultParams so form and renderer never drift.
func Schema() []Field {
	d := DefaultParams()
	raw, _ := json.Marshal(d)
	var defs map[string]any
	_ = json.Unmarshal(raw, &defs)
	mk := func(key, label, group, typ string, opts []string, lo, hi *float64) Field {
		return Field{Key: key, Label: label, Group: group, Type: typ, Options: opts, Min: lo, Max: hi, Default: defs[key]}
	}
	return []Field{
		mk("layout", "布局", "样式", "enum", []string{"grid2", "grid3", "single", "golden"}, nil, nil),
		mk("mode", "模式", "样式", "enum", []string{"static", "anim", "slideshow"}, nil, nil),
		mk("sort", "海报排序", "样式", "enum", []string{"rating", "year", "random"}, nil, nil),
		mk("posters", "海报数量", "样式", "int", nil, fp(1), fp(16)),
		mk("cols", "列数(0自动)", "样式", "int", nil, fp(0), fp(6)),
		mk("gap", "间距", "样式", "int", nil, fp(0), fp(40)),
		mk("cornerRadius", "圆角", "样式", "int", nil, fp(0), fp(80)),
		mk("angle", "文字倾角", "样式", "float", nil, fp(-30), fp(30)),
		mk("showText", "显示标题", "文字", "bool", nil, nil, nil),
		mk("text", "自定义文字", "文字", "string", nil, nil, nil),
		mk("fontFamily", "字体", "文字", "string", nil, nil, nil),
		mk("fontSize", "字号", "文字", "int", nil, fp(12), fp(160)),
		mk("fontWeight", "字重", "文字", "int", nil, fp(100), fp(900)),
		mk("textColor", "文字颜色", "文字", "color", nil, nil, nil),
		mk("strokeColor", "描边颜色", "文字", "color", nil, nil, nil),
		mk("strokeWidth", "描边宽度", "文字", "int", nil, fp(0), fp(12)),
		mk("shadow", "文字阴影", "文字", "bool", nil, nil, nil),
		mk("align", "对齐", "文字", "enum", []string{"left", "center", "right"}, nil, nil),
		mk("vertical", "垂直位置", "文字", "enum", []string{"top", "middle", "bottom"}, nil, nil),
		mk("padding", "边距", "文字", "int", nil, fp(0), fp(120)),
		mk("showCount", "显示数量", "文字", "bool", nil, nil, nil),
		mk("countTemplate", "数量模板", "文字", "string", nil, nil, nil),
		mk("subtitle", "副标题", "文字", "string", nil, nil, nil),
		mk("background", "背景色", "背景", "string", nil, nil, nil),
		mk("overlay", "遮罩", "背景", "enum", []string{"none", "gradient", "solid"}, nil, nil),
		mk("overlayAlpha", "遮罩透明度", "背景", "float", nil, fp(0), fp(1)),
		mk("blur", "背景模糊", "背景", "int", nil, fp(0), fp(40)),
		mk("brightness", "亮度", "背景", "float", nil, fp(0.5), fp(1.5)),
		mk("contrast", "对比度", "背景", "float", nil, fp(0.5), fp(1.5)),
		mk("saturation", "饱和度", "背景", "float", nil, fp(0), fp(2)),
		mk("animated", "生成动图", "输出", "bool", nil, nil, nil),
		mk("format", "格式", "输出", "enum", []string{"jpeg", "webp", "png"}, nil, nil),
		mk("quality", "质量", "输出", "int", nil, fp(40), fp(100)),
		mk("width", "宽度", "输出", "int", nil, fp(300), fp(1200)),
		mk("height", "高度", "输出", "int", nil, fp(450), fp(1800)),
	}
}
