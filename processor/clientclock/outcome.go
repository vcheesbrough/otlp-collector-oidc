package clientclock

// outcome is what the processor did with one request's client time. Its
// String is the outcome label of the request counter, so it is a closed set:
// a new outcome is a new constant, and the exhaustive linter fails every
// switch that misses it. Nothing the client sent is ever a label value.
type outcome int

const (
	// outcomeCorrected: the header was read and every timestamp shifted.
	outcomeCorrected outcome = iota
	// outcomeNoHeader: the request carried no client time.
	outcomeNoHeader
	// outcomeInvalidHeader: the header was not one positive integer.
	outcomeInvalidHeader
	// outcomeOutOfBounds: the offset it implies exceeds max_offset.
	outcomeOutOfBounds
)

func (o outcome) String() string {
	switch o {
	case outcomeCorrected:
		return "corrected"
	case outcomeNoHeader:
		return "no_header"
	case outcomeInvalidHeader:
		return "invalid_header"
	case outcomeOutOfBounds:
		return "out_of_bounds"
	default:
		return "unknown"
	}
}

// signal is which pipeline a request came through. Its String is the signal
// label of the request counter.
type signal int

const (
	signalTraces signal = iota
	signalLogs
)

func (s signal) String() string {
	switch s {
	case signalTraces:
		return "traces"
	case signalLogs:
		return "logs"
	default:
		return "unknown"
	}
}
