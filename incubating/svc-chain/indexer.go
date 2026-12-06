package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type rpcBlockHeader struct {
	Number     string `json:"number"`
	Hash       string `json:"hash"`
	ParentHash string `json:"parentHash"`
}

type rpcLogEntry struct {
	Address          string   `json:"address"`
	Topics           []string `json:"topics"`
	Data             string   `json:"data"`
	BlockNumber      string   `json:"blockNumber"`
	BlockHash        string   `json:"blockHash"`
	TransactionHash  string   `json:"transactionHash"`
	TransactionIndex string   `json:"transactionIndex"`
	LogIndex         string   `json:"logIndex"`
	Removed          bool     `json:"removed"`
}

type WatcherSyncResult struct {
	WatcherID       int64  `json:"watcherId"`
	Chain           string `json:"chain"`
	HeadBlock       int64  `json:"headBlock"`
	SafeTargetBlock int64  `json:"safeTargetBlock"`
	FromBlock       int64  `json:"fromBlock"`
	ToBlock         int64  `json:"toBlock"`
	ReorgDetected   bool   `json:"reorgDetected"`
	ReorgForkBlock  int64  `json:"reorgForkBlock,omitempty"`
	ReorgedCount    int    `json:"reorgedCount"`
	ConfirmedCount  int    `json:"confirmedCount"`
	LastSyncedBlock int64  `json:"lastSyncedBlock"`
	Endpoint        string `json:"endpoint,omitempty"`
}

// ChainIndexer manages reorg-safe event synchronization using confirmations_required and block hash checkpoints.
type ChainIndexer struct {
	db      *gorm.DB
	gateway *ChainGateway
	pfc     *pfclient.Client
}

func NewChainIndexer(db *gorm.DB, gateway *ChainGateway, pfc *pfclient.Client) *ChainIndexer {
	return &ChainIndexer{
		db:      db,
		gateway: gateway,
		pfc:     pfc,
	}
}

func (idx *ChainIndexer) fetchBlockByNumber(ctx context.Context, tenantID int, chain string, blockNum int64) (*rpcBlockHeader, *ChainEndpoint, error) {
	raw, ep, err := idx.gateway.CallRPC(ctx, tenantID, chain, "eth_getBlockByNumber", []any{FormatHexQuantity(blockNum), false})
	if err != nil {
		return nil, ep, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, ep, fmt.Errorf("block %d not found on %s", blockNum, chain)
	}
	var hdr rpcBlockHeader
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return nil, ep, fmt.Errorf("decode block %d header: %w", blockNum, err)
	}
	hdr.Hash = strings.ToLower(strings.TrimSpace(hdr.Hash))
	hdr.ParentHash = strings.ToLower(strings.TrimSpace(hdr.ParentHash))
	return &hdr, ep, nil
}

func (idx *ChainIndexer) upsertCheckpoint(ctx context.Context, tenantID int, chain string, blockNum int64, blockHash, parentHash string) error {
	bh := strings.ToLower(strings.TrimSpace(blockHash))
	if bh == "" || blockNum <= 0 {
		return nil
	}
	cp := ChainBlockCheckpoint{
		TenantID:    tenantID,
		Chain:       chain,
		BlockNumber: blockNum,
		BlockHash:   bh,
		ParentHash:  strings.ToLower(strings.TrimSpace(parentHash)),
		CreatedAt:   time.Now().UTC(),
	}
	return idx.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "chain"}, {Name: "block_number"}},
		DoUpdates: clause.AssignmentColumns([]string{"block_hash", "parent_hash"}),
	}).Create(&cp).Error
}

// SyncWatcher runs one reorg-safe indexing pass for the specified tenant watcher.
func (idx *ChainIndexer) SyncWatcher(ctx context.Context, tenantID int, watcherID int64, actor string) (*WatcherSyncResult, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	watcherRepo := pform.NewTenantRepo[ChainWatcher](idx.db)

	watcher, err := watcherRepo.Find(tctx, watcherID)
	if err != nil {
		return nil, err
	}

	recordSyncErr := func(sErr error) (*WatcherSyncResult, error) {
		now := time.Now().UTC()
		_ = watcherRepo.Updates(tctx, watcher.ID, map[string]any{
			"last_error":   truncateString(sErr.Error(), 280),
			"last_sync_at": now,
		})
		return nil, sErr
	}

	// 1. Query chain head block via eth_blockNumber
	rawHead, ep, err := idx.gateway.CallRPC(ctx, tenantID, watcher.Chain, "eth_blockNumber", []any{})
	if err != nil {
		return recordSyncErr(err)
	}
	var headHex string
	if err := json.Unmarshal(rawHead, &headHex); err != nil {
		return recordSyncErr(fmt.Errorf("decode eth_blockNumber: %w", err))
	}
	headBlock, err := DecodeInt64Hex(headHex)
	if err != nil {
		return recordSyncErr(err)
	}

	confirmations := watcher.ConfirmationsRequired
	if confirmations < 0 {
		confirmations = 0
	}
	safeTarget := headBlock - int64(confirmations)
	if safeTarget < 0 {
		safeTarget = 0
	}

	endpointName := ""
	if ep != nil {
		endpointName = ep.Name
	}

	out := &WatcherSyncResult{
		WatcherID:       watcher.ID,
		Chain:           watcher.Chain,
		HeadBlock:       headBlock,
		SafeTargetBlock: safeTarget,
		LastSyncedBlock: watcher.LastSyncedBlock,
		Endpoint:        endpointName,
	}

	// 2. Verify canonical block hash at last_synced_block (and walk back checkpoints if a deep reorg occurred!)
	cursor := watcher.LastSyncedBlock
	for cursor > 0 {
		var cp ChainBlockCheckpoint
		cpErr := idx.db.WithContext(ctx).
			Where("tenant_id = ? AND chain = ? AND block_number = ?", tenantID, watcher.Chain, cursor).
			First(&cp).Error
		if cpErr != nil {
			// No stored checkpoint at cursor; stop walking back.
			break
		}

		hdr, _, bErr := idx.fetchBlockByNumber(ctx, tenantID, watcher.Chain, cursor)
		if bErr != nil {
			return recordSyncErr(bErr)
		}
		if hdr.Hash != "" && strings.EqualFold(hdr.Hash, cp.BlockHash) {
			// Canonical checkpoint verified!
			break
		}

		// CHAIN REORG DETECTED at block `cursor`!
		out.ReorgDetected = true
		out.ReorgForkBlock = cursor - 1

		var affectedEvents []ChainEvent
		if err := idx.db.WithContext(ctx).
			Where("tenant_id = ? AND chain = ? AND block_number >= ? AND status = ?",
				tenantID, watcher.Chain, cursor, "confirmed").
			Find(&affectedEvents).Error; err != nil {
			return recordSyncErr(err)
		}

		if len(affectedEvents) > 0 {
			if err := idx.db.WithContext(ctx).Model(&ChainEvent{}).
				Where("tenant_id = ? AND chain = ? AND block_number >= ? AND status = ?",
					tenantID, watcher.Chain, cursor, "confirmed").
				Update("status", "reorged").Error; err != nil {
				return recordSyncErr(err)
			}
			out.ReorgedCount += len(affectedEvents)

			if idx.pfc != nil {
				for i := range affectedEvents {
					ev := affectedEvents[i]
					ev.Status = "reorged"
					hydrateEvent(&ev)
					_ = idx.pfc.RealtimePush(ctx, pfclient.RealtimePushRequest{
						TenantID: tenantID,
						Topic:    "chain.events",
						Event:    "chain.event.reorged",
						Data:     ev,
					})
				}
			}
		}

		// Purge invalidated checkpoints >= cursor and roll back cursor by 1 block
		_ = idx.db.WithContext(ctx).
			Where("tenant_id = ? AND chain = ? AND block_number >= ?", tenantID, watcher.Chain, cursor).
			Delete(&ChainBlockCheckpoint{}).Error

		cursor--
	}

	if out.ReorgDetected && idx.pfc != nil {
		_ = idx.pfc.AuditRecord(ctx, pfclient.AuditEvent{
			TenantID: tenantID,
			Service:  "svc-chain",
			Actor:    actor,
			Action:   "chain.indexer.reorg_rollback",
			Target:   fmt.Sprintf("%s:watcher:%d", watcher.Chain, watcher.ID),
			Detail:   fmt.Sprintf("reorg detected; rolled back to block %d, marked %d events reorged", cursor, out.ReorgedCount),
		})
	}

	// Persist rolled-back cursor if reorg happened even before fetching new logs
	if cursor != watcher.LastSyncedBlock {
		watcher.LastSyncedBlock = cursor
		out.LastSyncedBlock = cursor
		_ = watcherRepo.Updates(tctx, watcher.ID, map[string]any{
			"last_synced_block": cursor,
		})
	}

	// 3. Index canonical logs in (cursor+1 .. safeTarget]
	if safeTarget <= cursor {
		now := time.Now().UTC()
		_ = watcherRepo.Updates(tctx, watcher.ID, map[string]any{
			"last_sync_at": now,
			"last_error":   "",
		})
		return out, nil
	}

	fromBlock := cursor + 1
	if cursor == 0 {
		if safeTarget > 2000 {
			fromBlock = safeTarget - 1000
		} else {
			fromBlock = 1
		}
	}
	// Cap per-sync range to 2,000 blocks to stay friendly with public RPC limits
	toBlock := safeTarget
	if toBlock-fromBlock > 2000 {
		toBlock = fromBlock + 2000
	}
	out.FromBlock = fromBlock
	out.ToBlock = toBlock

	filter := map[string]any{
		"fromBlock": FormatHexQuantity(fromBlock),
		"toBlock":   FormatHexQuantity(toBlock),
		"address":   watcher.ContractAddress,
		"topics":    []string{watcher.Topic0},
	}
	rawLogs, logsEP, err := idx.gateway.CallRPC(ctx, tenantID, watcher.Chain, "eth_getLogs", []any{filter})
	if err != nil {
		return recordSyncErr(err)
	}
	if logsEP != nil {
		out.Endpoint = logsEP.Name
	}

	var logs []rpcLogEntry
	if len(rawLogs) > 0 && string(rawLogs) != "null" {
		if err := json.Unmarshal(rawLogs, &logs); err != nil {
			return recordSyncErr(fmt.Errorf("decode eth_getLogs: %w", err))
		}
	}

	checkpointSaved := make(map[int64]string)
	for _, lg := range logs {
		if lg.Removed {
			continue
		}
		blkNum, err := DecodeInt64Hex(lg.BlockNumber)
		if err != nil {
			continue
		}
		logIdx, _ := DecodeInt64Hex(lg.LogIndex)
		blkHash := strings.ToLower(strings.TrimSpace(lg.BlockHash))
		txHash := strings.ToLower(strings.TrimSpace(lg.TransactionHash))
		contractAddr := strings.TrimSpace(lg.Address)
		if cs, csErr := EIP55Checksum(contractAddr); csErr == nil {
			contractAddr = cs
		} else if cs2, csErr2 := EIP55Checksum(watcher.ContractAddress); csErr2 == nil {
			contractAddr = cs2
		}

		topicsJSONBytes, _ := json.Marshal(lg.Topics)
		decoded := DecodeEventLog(watcher.EventSignature, lg.Topics, lg.Data)
		decodedJSONBytes, _ := json.Marshal(decoded)

		topic0 := watcher.Topic0
		if len(lg.Topics) > 0 && strings.TrimSpace(lg.Topics[0]) != "" {
			topic0 = strings.ToLower(strings.TrimSpace(lg.Topics[0]))
		}
		dataHex := strings.TrimSpace(lg.Data)
		if dataHex == "" {
			dataHex = "0x"
		}

		ev := ChainEvent{
			TenantID:        tenantID,
			WatcherID:       watcher.ID,
			Chain:           watcher.Chain,
			BlockNumber:     blkNum,
			BlockHash:       blkHash,
			TxHash:          txHash,
			LogIndex:        int(logIdx),
			ContractAddress: contractAddr,
			Topic0:          topic0,
			TopicsJSON:      string(topicsJSONBytes),
			DataHex:         dataHex,
			DecodedJSON:     string(decodedJSONBytes),
			Status:          "confirmed",
			CreatedAt:       time.Now().UTC(),
		}

		res := idx.db.WithContext(ctx).Clauses(clause.OnConflict{
			Columns: []clause.Column{
				{Name: "tenant_id"},
				{Name: "watcher_id"},
				{Name: "block_hash"},
				{Name: "tx_hash"},
				{Name: "log_index"},
			},
			DoNothing: true,
		}).Create(&ev)
		if res.Error != nil {
			return recordSyncErr(res.Error)
		}

		if blkHash != "" {
			checkpointSaved[blkNum] = blkHash
		}

		if res.RowsAffected > 0 {
			out.ConfirmedCount++
			hydrateEvent(&ev)
			if idx.pfc != nil {
				_ = idx.pfc.RealtimePush(ctx, pfclient.RealtimePushRequest{
					TenantID: tenantID,
					Topic:    "chain.events",
					Event:    "chain.event.confirmed",
					Data:     ev,
				})
			}
		}
	}

	for blkNum, blkHash := range checkpointSaved {
		_ = idx.upsertCheckpoint(ctx, tenantID, watcher.Chain, blkNum, blkHash, "")
	}

	// Ensure checkpoint at `toBlock` is recorded with canonical block hash & parentHash
	if hdr, _, hErr := idx.fetchBlockByNumber(ctx, tenantID, watcher.Chain, toBlock); hErr == nil && hdr != nil && hdr.Hash != "" {
		_ = idx.upsertCheckpoint(ctx, tenantID, watcher.Chain, toBlock, hdr.Hash, hdr.ParentHash)
	}

	now := time.Now().UTC()
	out.LastSyncedBlock = toBlock
	if err := watcherRepo.Updates(tctx, watcher.ID, map[string]any{
		"last_synced_block": toBlock,
		"last_sync_at":      now,
		"last_error":        "",
	}); err != nil {
		return nil, err
	}

	return out, nil
}
