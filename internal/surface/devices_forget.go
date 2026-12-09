package surface

import (
	"errors"
	"fmt"
	"log"
	"sort"
)

// Sentinel failures of the shared device-removal core. The HTTP handler and
// the control socket map them to their own status vocabularies.
var (
	errDevicesUnavailable = errors.New("devices door unavailable")
	errDeviceBadID        = errors.New("not found")
)

// forgetResult reports what removing one device changed.
type forgetResult struct {
	DeviceID       string `json:"device_id"`
	DisplayName    string `json:"display_name"`
	TokensRevoked  int    `json:"tokens_revoked"`
	SessionsClosed int    `json:"sessions_closed"`
}

// forgetAllResult reports a bulk removal. OrphanTokensRevoked counts
// device-bound credentials that no device record owned any more.
type forgetAllResult struct {
	Devices             []forgetResult `json:"forgotten"`
	OrphanTokensRevoked int            `json:"orphan_tokens_revoked"`
}

// forgetDevice is the single decision path behind DELETE /v1/devices/<id> and
// the control socket's DEVICES verbs. It removes the device record, revokes
// every credential bound to it, closes its live stream and RPC sessions
// (CUSTOS-SPEC amendment v16: forgetting revokes live authority), and writes
// the device_forgotten audit line attributed to actor.
//
// The id is matched exactly everywhere: a device whose id merely begins with
// another's (a collision-suffixed id) is never affected.
func (s *Server) forgetDevice(id, actor string) (forgetResult, error) {
	door := s.getDeviceDoor()
	if door == nil {
		return forgetResult{}, errDevicesUnavailable
	}
	if err := door.ValidateID(id); err != nil {
		return forgetResult{}, errDeviceBadID
	}

	res := forgetResult{DeviceID: id, DisplayName: id}
	if dev, err := door.Get(id); err == nil {
		res.DisplayName = dev.DisplayName
	}

	if err := door.Forget(id); err != nil {
		return res, fmt.Errorf("forget failed: %w", err)
	}

	if s.Store != nil {
		revoked, rerr := s.Store.RevokeDevice(id)
		if rerr != nil {
			log.Printf("surface: failed to revoke tokens bound to device %s: %v", logSanitize(id), rerr) //nolint:gosec // logSanitize neutralizes control chars
		} else {
			res.TokensRevoked = revoked
			log.Printf("surface: revoked %d token(s) bound to device %s", revoked, logSanitize(id))
		}
	}

	if s.devicesBroker != nil {
		s.devicesBroker.CloseStream(id)
	}

	// CUSTOS-SPEC amendment v16 (issue #344): terminate every RPC session that
	// auth.hello'd with a credential bound to this device; sockets are closed
	// with the registry lock released.
	if n := s.closeDeviceConns(id); n > 0 {
		res.SessionsClosed = n
		log.Printf("surface: terminated %d live session(s) for forgotten device %s", n, logSanitize(id))
	}

	s.devicePendingMu.Lock()
	delete(s.devicePending, id)
	s.devicePendingMu.Unlock()

	s.pokeDeviceRail()

	_ = door.Audit(AuditKindDeviceForgotten, DeviceAuditPayload{
		DeviceID:    id,
		DisplayName: res.DisplayName,
		Actor:       actor,
	})
	return res, nil
}

// forgetAllDevices removes every paired device and then sweeps any remaining
// device-bound credential. Ordinary API/web credentials are untouched. A device
// that fails to be removed does not stop the others; the failures are joined in
// the returned error and the result still lists everything that was removed.
func (s *Server) forgetAllDevices(actor string) (forgetAllResult, error) {
	door := s.getDeviceDoor()
	if door == nil {
		return forgetAllResult{}, errDevicesUnavailable
	}

	cards := door.List()
	sort.Slice(cards, func(i, j int) bool { return cards[i].DeviceID < cards[j].DeviceID })

	out := forgetAllResult{Devices: []forgetResult{}}
	var errs []error
	for _, c := range cards {
		res, err := s.forgetDevice(c.DeviceID, actor)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.DeviceID, err))
			continue
		}
		out.Devices = append(out.Devices, res)
	}

	if s.Store != nil {
		n, err := s.Store.RevokeDeviceTokens()
		if err != nil {
			errs = append(errs, fmt.Errorf("sweep device credentials: %w", err))
		} else {
			out.OrphanTokensRevoked = n
		}
	}
	return out, errors.Join(errs...)
}
