package connector

// Bartleby patch (not upstream): fetch threads Facebook only announces.
//
// A new Marketplace inquiry arrives as two empty thread upserts (no messages, type 2 then 0) and a
// lazyThreadForcedFetch stored procedure naming the thread. Upstream skips that procedure, so the
// thread stayed a nameless type-0 portal with no room and no messages, and the buyer never
// reached the app (measured on Alex's account, 2026-12-16, threads 1190066090185874 and
// 2676381306119927). Answering it with the same CreateThreadTask that verifyThreadExists uses
// makes Facebook send the full thread, which creates the room and backfills it.

import (
	"context"

	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/metaid"
)

// maxEmptyThreadRequests bounds the sweep at connect, so a long-lived account with many dead
// placeholders cannot flood Facebook with requests.
const maxEmptyThreadRequests = 40

// requestThread asks Facebook for a thread's full info and messages, once per connection.
func (m *MetaClient) requestThread(threadKey int64, reason string) {
	if threadKey <= 0 || m.Client == nil || !m.requestedThreads.Add(threadKey) {
		return
	}
	log := m.UserLogin.Log.With().Int64("thread_id", threadKey).Str("reason", reason).Logger()
	go func() {
		_, err := m.Client.ExecuteTasks(log.WithContext(m.Main.Bridge.BackgroundCtx), &socket.CreateThreadTask{
			ThreadFBID: threadKey,
			SyncGroup:  1,
		})
		if err != nil {
			log.Err(err).Msg("Failed to request thread")
			m.requestedThreads.Remove(threadKey)
			return
		}
		log.Info().Msg("Requested thread")
	}()
}

// handleForcedFetches answers every lazyThreadForcedFetch in a table.
func (m *MetaClient) handleForcedFetches(tbl *table.LSTable) {
	for _, fetch := range tbl.LSLazyThreadForcedFetch {
		m.requestThread(fetch.ThreadKey, "lazy thread forced fetch")
	}
}

// requestEmptyThreads re-requests threads left behind before this patch: portals of unknown type
// that never got a room. It runs once per connect and touches only this login's portals.
func (m *MetaClient) requestEmptyThreads(ctx context.Context) {
	portals, err := m.Main.Bridge.DB.Portal.GetAll(ctx)
	if err != nil {
		m.UserLogin.Log.Err(err).Msg("Failed to list portals for empty thread sweep")
		return
	}
	requested := 0
	for _, portal := range portals {
		if requested >= maxEmptyThreadRequests {
			break
		}
		if portal.MXID != "" || (portal.Receiver != "" && portal.Receiver != m.UserLogin.ID) {
			continue
		}
		meta, ok := portal.Metadata.(*metaid.PortalMetadata)
		if !ok || meta.ThreadType != table.UNKNOWN_THREAD_TYPE {
			continue
		}
		key := metaid.ParseFBPortalID(portal.ID)
		if key <= 0 {
			continue
		}
		m.requestThread(key, "empty placeholder at connect")
		requested++
	}
	if requested > 0 {
		m.UserLogin.Log.Info().Int("count", requested).Msg("Requested empty placeholder threads")
	}
}
