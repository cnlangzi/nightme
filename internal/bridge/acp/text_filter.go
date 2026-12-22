package acp

// TextFilter decides whether an inbound reply-text chunk is
// user-visible prose. It runs before the chunk enters the text
// buffer and the per-turn accumulator. Returning ok=false drops the
// chunk entirely; the returned string is what gets buffered.
//
// A bridge installs one when its agent forwards model-side markup as
// ordinary reply text — markup the user must not see but the agent
// still needs to receive.
type TextFilter func(text string) (keep string, ok bool)

// SetTextFilter installs the filter that screens inbound reply text.
// Passing nil removes it.
//
// The filter applies to the reply-text kinds only (agent_message_chunk
// and message_chunk). The reasoning stream (agent_thought_chunk) is
// not filtered — a chunk the filter rejects never reaches the reply
// buffer, the per-turn accumulator or the chat.
//
// Safe to call once after Start returns: the read pump reads the
// filter through an atomic pointer, so the install cannot race the
// pump.
func (d *driver) SetTextFilter(f TextFilter) {
	if f == nil {
		d.textFilter.Store(nil)
		return
	}
	d.textFilter.Store(&f)
}

// filterText applies the installed filter to one inbound reply chunk.
// A driver with no filter keeps the chunk unchanged.
func (d *driver) filterText(text string) (string, bool) {
	f := d.textFilter.Load()
	if f == nil {
		return text, true
	}
	return (*f)(text)
}
