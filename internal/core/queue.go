package core

// Admission is whether a conversation whose message would start a turn may
// start it now.
type Admission int

const (
	// AdmitWait keeps the conversation in line until a slot is free.
	AdmitWait Admission = iota
	// AdmitStart lets the conversation start its turn now.
	AdmitStart
	// AdmitRefuse turns the conversation away: the line is full.
	AdmitRefuse
)

func (a Admission) String() string {
	switch a {
	case AdmitStart:
		return "start"
	case AdmitRefuse:
		return "refuse"
	default:
		return "wait"
	}
}

// AdmitInput is everything the queue looks at when a conversation wants a
// turn.
type AdmitInput struct {
	// Slots is how many turns may run at once (queue.slots).
	Slots int
	// Size is how many conversations may wait in line (queue.size).
	Size int
	// InUse is how many slots live runs and starting turns take.
	InUse int
	// Ready reports that the responder has read every recently active
	// thread since it started, so it knows which runs are live.
	Ready bool
	// InLine reports that the conversation already has a place in line.
	InLine bool
	// Ahead is how many conversations that could start now are ahead of it:
	// those before it in line, or every one in line when it has no place.
	Ahead int
	// Waiting is how many other conversations are in line.
	Waiting int
}

// Admit decides whether a conversation starts a turn, waits in line or is
// turned away:
//
//	responder not ready yet              → wait
//	a free slot for it and those ahead   → start
//	in line                              → wait
//	line full                            → refuse
//	otherwise                            → wait, at the back of the line
//
// Before the responder is ready nobody starts, so a restart cannot start a
// turn next to a live one, and nobody is refused: the line was accepted
// before the restart.
func Admit(in AdmitInput) Admission {
	switch {
	case !in.Ready:
		return AdmitWait
	case in.Ahead < in.Slots-in.InUse:
		return AdmitStart
	case in.InLine:
		return AdmitWait
	case in.Waiting >= in.Size:
		return AdmitRefuse
	default:
		return AdmitWait
	}
}
