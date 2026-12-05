package domrec

// Names returns the binding, control and block names (tests look for them in the page).
func (r *Recorder) Names() []string { return []string{r.bind, r.ctl, r.block} }
