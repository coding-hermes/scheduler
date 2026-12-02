package api

// Audit-write lifecycle.
//
// Federation answers are audited through LogEvent on the goroutine that
// produced them. A federation answer can outlive the request that asked for
// it (a bus continuation, a fan-out leg that lands after the collector's
// ceiling), so closing the scheduler *sql.DB without first draining those
// writes produces the "FEDERATION AUDIT WRITE FAILED ... sql: database is
// closed" teardown race.
//
// beginAudit/endAudit bracket every audit write. DrainAudits closes the gate
// and waits for the in-flight writes, making the order explicit:
//
//	loop.Stop()
//	srv.DrainAudits()
//	db.Close()
//
// After DrainAudits, later audit writes are dropped rather than logged against
// a closed database. That is deliberate: the process (or test) is shutting
// down, and a best-effort audit row has nowhere left to go.

// beginAudit registers one in-flight audit write. It returns false once
// DrainAudits has begun, so a late answer cannot start a write after the drain.
func (s *Server) beginAudit() bool {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if s.auditClosing {
		return false
	}
	s.auditWG.Add(1)
	return true
}

// endAudit releases one beginAudit registration.
func (s *Server) endAudit() { s.auditWG.Done() }

// DrainAudits stops new federation audit writes and waits for in-flight ones.
// Call it after the scheduler loop has stopped and before closing the *sql.DB.
// It is idempotent and safe to call when no audit ever ran.
func (s *Server) DrainAudits() {
	s.auditMu.Lock()
	s.auditClosing = true
	s.auditMu.Unlock()
	s.auditWG.Wait()
}
