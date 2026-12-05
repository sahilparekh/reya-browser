package shot

import "github.com/sahilparekh/reya-browser/internal/cdp"

// children returns the attached cross-site frame sessions whose parent is s.
func children(s *cdp.Session) []*cdp.Session {
	var out []*cdp.Session
	for _, c := range s.Conn().Sessions() {
		if c.TargetType() == "iframe" && c.Parent() != nil && c.Parent().ID() == s.ID() {
			out = append(out, c)
		}
	}
	return out
}
