package surface

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

// Device administration over the control socket. The socket is a unix socket
// in the hearth directory with mode 0600, so reaching it already proves local
// ownership of the hearth; these verbs need no bearer token.
//
//	DEVICES list           -> OK {"devices":[...]}
//	DEVICES forget <id>    -> OK {"forgotten":[{...}],"orphan_tokens_revoked":0}
//	DEVICES forget-all     -> OK {"forgotten":[...],"orphan_tokens_revoked":N}
//
// Failures reply "ERR <reason>". The CLI owns confirmation prompts; the socket
// only enforces what it is asked.
const (
	devicesSocketPrefix = "DEVICES"
	// devicesSocketActor attributes the device_forgotten audit line to the
	// operator's CLI rather than to the HTTP surface.
	devicesSocketActor = "cli"
)

// DeviceListEntry is one row of DEVICES list.
type DeviceListEntry struct {
	DeviceID     string  `json:"device_id"`
	DisplayName  string  `json:"display_name"`
	State        string  `json:"state"`
	LastSeen     *string `json:"last_seen"`
	RegisteredAt string  `json:"registered_at"`
}

// DeviceListReply is the payload of DEVICES list.
type DeviceListReply struct {
	Devices []DeviceListEntry `json:"devices"`
}

// DeviceForgetReply is the payload of DEVICES forget and forget-all.
type DeviceForgetReply struct {
	Forgotten           []DeviceForgotten `json:"forgotten"`
	OrphanTokensRevoked int               `json:"orphan_tokens_revoked"`
}

// DeviceForgotten describes one removed device.
type DeviceForgotten struct {
	DeviceID       string `json:"device_id"`
	DisplayName    string `json:"display_name"`
	TokensRevoked  int    `json:"tokens_revoked"`
	SessionsClosed int    `json:"sessions_closed"`
}

func isDevicesSocketCmd(cmd string) bool {
	return cmd == devicesSocketPrefix || strings.HasPrefix(cmd, devicesSocketPrefix+" ")
}

func (s *Server) handleDevicesSocket(conn net.Conn, cmd string) {
	fields := strings.Fields(cmd)
	if len(fields) < 2 {
		fmt.Fprint(conn, "ERR usage: DEVICES list|forget <id>|forget-all\n")
		return
	}
	door := s.getDeviceDoor()
	if door == nil {
		fmt.Fprint(conn, "ERR devices door unavailable\n")
		return
	}

	switch fields[1] {
	case "list":
		if len(fields) != 2 {
			fmt.Fprint(conn, "ERR usage: DEVICES list\n")
			return
		}
		cards := door.List()
		sort.Slice(cards, func(i, j int) bool { return cards[i].DeviceID < cards[j].DeviceID })
		reply := DeviceListReply{Devices: make([]DeviceListEntry, 0, len(cards))}
		for _, c := range cards {
			reply.Devices = append(reply.Devices, DeviceListEntry{
				DeviceID:     c.DeviceID,
				DisplayName:  c.DisplayName,
				State:        c.State,
				LastSeen:     c.LastSeen,
				RegisteredAt: c.RegisteredAt,
			})
		}
		writeSocketJSON(conn, reply)

	case "forget":
		if len(fields) != 3 {
			fmt.Fprint(conn, "ERR usage: DEVICES forget <id>\n")
			return
		}
		id := fields[2]
		// An unknown id is an operator mistake, not a no-op: the HTTP route is
		// idempotent, but a CLI that reports success for a typo would hide it.
		if err := door.ValidateID(id); err != nil {
			fmt.Fprint(conn, "ERR no such device\n")
			return
		}
		if _, err := door.Get(id); err != nil {
			fmt.Fprint(conn, "ERR no such device\n")
			return
		}
		res, err := s.forgetDevice(id, devicesSocketActor)
		if err != nil {
			fmt.Fprintf(conn, "ERR %s\n", oneLine(err.Error()))
			return
		}
		writeSocketJSON(conn, DeviceForgetReply{Forgotten: []DeviceForgotten{DeviceForgotten(res)}})

	case "forget-all":
		if len(fields) != 2 {
			fmt.Fprint(conn, "ERR usage: DEVICES forget-all\n")
			return
		}
		all, err := s.forgetAllDevices(devicesSocketActor)
		reply := DeviceForgetReply{
			Forgotten:           make([]DeviceForgotten, 0, len(all.Devices)),
			OrphanTokensRevoked: all.OrphanTokensRevoked,
		}
		for _, d := range all.Devices {
			reply.Forgotten = append(reply.Forgotten, DeviceForgotten(d))
		}
		if err != nil {
			// Report what was removed alongside the failure so the operator
			// is never told "nothing happened" after a partial removal.
			b, merr := json.Marshal(reply)
			if merr != nil {
				fmt.Fprintf(conn, "ERR %s\n", oneLine(err.Error()))
				return
			}
			fmt.Fprintf(conn, "ERR %s | partial: %s\n", oneLine(err.Error()), b)
			return
		}
		writeSocketJSON(conn, reply)

	default:
		fmt.Fprint(conn, "ERR unknown DEVICES verb\n")
	}
}

func writeSocketJSON(conn net.Conn, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprint(conn, "ERR encode reply\n")
		return
	}
	fmt.Fprintf(conn, "OK %s\n", b)
}

// oneLine keeps a reply on a single protocol line.
func oneLine(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

// DevicesViaSocket sends one DEVICES command (for example "list",
// "forget <id>" or "forget-all") to a running hearthd's control socket and
// returns the JSON payload of the OK reply. A missing or dead socket returns
// an error wrapping ErrNotListening; an ERR reply is returned as an error.
func DevicesViaSocket(path, args string) ([]byte, error) {
	d := net.Dialer{Timeout: socketTimeout}
	conn, err := d.DialContext(context.Background(), "unix", path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotListening, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(backupAckTimeout))

	if _, err := fmt.Fprintf(conn, "%s %s\n", devicesSocketPrefix, args); err != nil {
		return nil, err
	}
	line, err := bufio.NewReaderSize(conn, 1<<20).ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("read devices reply: %w", err)
	}
	line = trimCR(line)
	switch {
	case strings.HasPrefix(line, "OK "):
		return []byte(strings.TrimPrefix(line, "OK ")), nil
	case strings.HasPrefix(line, "ERR "):
		return nil, errors.New(strings.TrimPrefix(line, "ERR "))
	default:
		return nil, fmt.Errorf("unexpected devices reply: %s", line)
	}
}
