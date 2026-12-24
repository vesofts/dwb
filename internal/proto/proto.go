// Package proto defines the wire format shared by relay, dwb-host and dwb.
//
// Every interaction is an RPC initiated by the client (dwb): the client POSTs a
// Request to the relay, the relay hands it to the host via long polling, the
// host executes it and POSTs a Response back, and the relay returns it to the
// waiting client. User messages travel back as the Response of a "wait" call.
package proto

import (
	"crypto/rand"
	"encoding/hex"
)

// Optional headers between relay and dwb-host; either side ignores them when
// the other is an older build.
const (
	// HeaderRelayBoot, on /v1/host/next responses, identifies the relay
	// process. A change means the relay restarted and forgot every request it
	// had handed out; the same value across an outage means it did not.
	HeaderRelayBoot = "X-Dwb-Relay-Boot"
	// HeaderReply, on /v1/host/reply responses: whether the relay still
	// waited for that reply.
	HeaderReply  = "X-Dwb-Reply"
	ReplyOK      = "ok"      // taken for the waiting request
	ReplyDup     = "dup"     // this reply already arrived (a retry)
	ReplyUnknown = "unknown" // nobody waits for it: relay restarted, or the request expired
	// HeaderClientAck: "1" on every dwb request from a build that acknowledges
	// the console messages it printed (Request.Ack, POST /v1/client/ack).
	HeaderClientAck = "X-Dwb-Ack"
	// HeaderClientReminder: client renders relay hints separately from tool output.
	HeaderClientReminder = "X-Dwb-Reminder"
	// HeaderUpdateID, on /v1/host/resume: the update run (OpUpdate Args[1])
	// that restarted this dwb-host, so the relay confirms that very restart.
	HeaderUpdateID = "X-Dwb-Update"
	// HeaderOfflineTimeout is sent by machine daemons that propagate the
	// session offline timeout through child startup and registration.
	HeaderOfflineTimeout = "X-Dwb-Offline-Timeout"
)

// Ops understood by the host.
const (
	OpRead    = "read"
	OpWrite   = "write"
	OpEdit    = "edit"
	OpBash    = "bash"
	OpBGWait  = "bg-wait"
	OpPullImg = "pull-img"
	// OpPhone: a phone tool call (screenshot, tap, memory, ...). The relay does
	// not send it to the session's dwb-host: it routes it to the account's
	// phone executor (the androidv2 app), which polls /v1/phone/next like a
	// host. Args[0] is the tool, the rest are its arguments; Stdin carries text
	// payloads (typed text, a memory value); results come back in Output and
	// Files (a screenshot is a PNG File).
	OpPhone = "phone"
	// OpBrowser and OpComputer: browser use and computer use on the user's own
	// computer. Unlike OpPhone they are not routed anywhere special: they reach
	// the session's dwb-host like OpBash does, and the host hands them to the
	// operator that the DWB desktop app runs (operator/). Args[0] is the
	// command (browser: open, snapshot, click, ...; computer: a Cua Driver tool
	// name), the rest are its arguments; Stdin carries text payloads (typed
	// text, JavaScript, JSON arguments); results come back in Output and Files
	// (screenshots are image Files). The relay forwards them and records them
	// in the transcript, nothing more.
	OpBrowser  = "browser"
	OpComputer = "computer"
	OpSay      = "say"
	OpWait     = "wait"
	OpBye      = "bye"
	OpPing     = "ping"
	OpContext  = "context" // user's agent instruction files and skill list
	OpInput    = "input"   // relay -> host: a message the user typed in the web console
	OpPlan     = "plan"    // agent asks the user to approve a plan
	OpConfirm  = "confirm" // agent asks the user a question (yes/no or options)

	// from the web console, relayed to dwb-host
	OpAnswer   = "answer"   // the user's decision on an approval, plan or question
	OpSettings = "settings" // auto-approve / full-access switches
	// OpTree (relay -> session dwb-host), Args [rel, "-a"?]: list a directory
	// of the session's workspace (rel "" is the root) for the changes panel.
	// Read-only, confined to the workspace; -a includes dot entries, .git is
	// never listed. Exit 0 with JSON {path, entries:[{name, path, dir, size,
	// mod}], more?}; exit 1 with an error text ("outside the workspace", ...).
	OpTree = "tree"
	// OpPeek (relay -> session dwb-host), Args [rel]: read one regular file of
	// the workspace for the web page. Exit 0 with JSON {path, size, binary,
	// too_large, text?}: text only when the file is at most 2 MiB and not
	// binary (NUL or invalid UTF-8 in its first 8000 bytes).
	OpPeek = "peek"

	// machine daemon (dwb-host -daemon)
	OpList  = "ls"    // list a directory
	OpStart = "start" // start a session in a directory
	OpWake  = "wake"  // restart the dwb-host of a saved session whose host went away
	// OpRestart (daemon): Args [RestartPrepare, version] makes the dwb-host
	// binary on disk report version; Args [RestartStart, dir, name, pid, id]
	// waits until the session's process is gone by itself (its run lock is
	// free; never killed) and starts it again from that binary, telling it the
	// update id. Idempotent per session name and id.
	OpRestart = "restart"

	// OpUpdate (relay -> session dwb-host), Args [version, id]: stop for an
	// update if idle; relay-internal, never accepted from clients. Exit 0
	// with an UpdateAck: the host takes no new agent ops and exits; its saved
	// session (same code and token) is resumed by the restarted process.
	// UpdateRefusedExit with a reason (UpdateBusy, ...) leaves it running.
	OpUpdate = "update"
)

const (
	RestartPrepare = "prepare"
	RestartStart   = "start"

	UpdateRefusedExit = 75

	UpdateBusy         = "busy"          // an agent op is running
	UpdateBGJob        = "bg_job"        // a background job is running
	UpdateAsk          = "ask"           // an approval, plan or question is open
	UpdateTerminal     = "terminal"      // a terminal session: restart it by hand
	UpdateStillRunning = "still_running" // daemon: the old process did not exit
)

// UpdateAck is the session host's answer when it accepts OpUpdate.
type UpdateAck struct {
	PID     int    `json:"pid"`
	Version string `json:"version"`
}

type Request struct {
	ID      string   `json:"id"`
	Op      string   `json:"op"`
	Args    []string `json:"args,omitempty"`
	Stdin   string   `json:"stdin,omitempty"`
	Timeout int      `json:"timeout,omitempty"` // seconds the host may spend on it
	Say     string   `json:"say,omitempty"`     // progress note shown to the user before running
	Files   []File   `json:"files,omitempty"`   // input: files attached in the web console
	// MsgID, on OpInput, identifies a web console message across retries,
	// relay restarts and host restarts; the host stores it durably before
	// acknowledging and ignores repeats. Redeliver: the relay lost track of a
	// message the host had already handed on (relay restart, or the agent never
	// fetched the response); the host queues it again even if it was consumed.
	MsgID     string `json:"msg_id,omitempty"`
	Redeliver bool   `json:"redeliver,omitempty"`
	// Ack, from dwb: console message ids (Response.MsgIDs) it has written to
	// its stdout, that is to the agent's tool output. Not proof the agent
	// acted on them. Sent again only until a relay response arrives.
	Ack []string `json:"ack,omitempty"`
}

// Response.Inbox values: the host's answer to an OpInput carrying a MsgID.
// Older hosts leave it empty, which proves nothing about persistence.
const (
	InboxStored   = "stored"   // written to the host's durable inbox
	InboxDup      = "dup"      // already stored and still waiting for the agent
	InboxConsumed = "consumed" // already handed on in a reply; not queued again
	InboxFull     = "full"     // not stored; the relay keeps it and retries later
	InboxFailed   = "failed"   // not stored (disk error, attachment); retried later
)

type File struct {
	Name string `json:"name"`
	Data []byte `json:"data"`
}

type Response struct {
	Reminder string   `json:"reminder,omitempty"` // relay to capable agent only, never user input
	ID       string   `json:"id"`
	Output   string   `json:"output"`
	ExitCode int      `json:"exit_code"`
	Steer    []string `json:"steer,omitempty"`   // user input typed while the agent was working
	BGDone   []string `json:"bg_done,omitempty"` // background jobs finished since last response
	Files    []File   `json:"files,omitempty"`
	Closed   bool     `json:"closed,omitempty"` // host session is gone
	// Pending means the host has not answered yet; poll /v1/client/result with
	// ID. Keeps every HTTP request short enough for proxies with ~60s timeouts.
	Pending bool `json:"pending,omitempty"`
	// MsgIDs: with Inbox set, the input this acknowledges; otherwise the web
	// console messages this response carries to the agent (Steer or a wait).
	MsgIDs []string `json:"msg_ids,omitempty"`
	Inbox  string   `json:"inbox,omitempty"`
	// Acked: of the request's Ack ids, those the relay has settled (acked, or
	// unknown to it); dwb stops sending them. Others are sent again.
	Acked []string `json:"acked,omitempty"`
}

type RegisterResp struct {
	Code      string `json:"code"`
	HostToken string `json:"host_token"`
	Owner     string `json:"owner,omitempty"` // account the session belongs to
	Web       string `json:"web,omitempty"`   // console URL of this session
}

type JoinReq struct {
	Code string `json:"code"`
}

type JoinResp struct {
	ClientToken string `json:"client_token"`
	HostInfo    string `json:"host_info"`
}

func RandHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
