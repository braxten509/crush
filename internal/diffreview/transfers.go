package diffreview

// HasEdits distinguishes an imported or deleted file from an authored
// content change.
func (f File) HasEdits() bool {
	if f.Kind == Deleted {
		return false
	}
	return f.Transfer == "" || f.Adds != 0 || f.Dels != 0 || len(f.Lines) > 1
}
