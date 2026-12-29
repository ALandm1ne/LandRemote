package transfer

// ControlV2 is the text side of ChannelLabelV2. Directory and resume
// messages are binary, including their version and request/transfer ID.
type ControlV2 struct {
	Op             string         `json:"op"`
	TransferID     uint64         `json:"transferId,omitempty"`
	RemotePath     string         `json:"remotePath,omitempty"`
	ConflictPolicy ConflictPolicy `json:"conflictPolicy,omitempty"`
	Cancel         bool           `json:"cancel,omitempty"`
	Attempt        string         `json:"attempt,omitempty"`
	Total          int64          `json:"total,omitempty"`
	Hashed         int64          `json:"hashed,omitempty"`
	ID             uint64         `json:"id,omitempty"`
	Chunks         uint64         `json:"chunks,omitempty"`
	Available      bool           `json:"available,omitempty"`
	MultiDrive     bool           `json:"multiDrive,omitempty"`
	Home           string         `json:"home,omitempty"`
	QuickRoots     []QuickRoot    `json:"quickRoots,omitempty"`
}

type QuickRoot struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

const (
	MaxControlV2Bytes = 4096
	// A receiver sends cumulative credit every half window, after writing
	// the chunks to disk. This bound is independent of SCTP backpressure.
	DiskWindowChunks = 64
)
