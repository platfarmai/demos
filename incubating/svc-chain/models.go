package main

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ── GORM Domain Models ──────────────────────────────────────────────

type ChainEndpoint struct {
	ID            int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID      int        `gorm:"column:tenant_id" json:"tenantId"`
	Chain         string     `gorm:"column:chain" json:"chain"`
	Family        string     `gorm:"column:family" json:"family"`
	ChainID       int64      `gorm:"column:chain_id" json:"chainId"`
	Name          string     `gorm:"column:name" json:"name"`
	RPCURL        string     `gorm:"column:rpc_url" json:"rpcUrl"`
	Priority      int        `gorm:"column:priority" json:"priority"`
	Enabled       bool       `gorm:"column:enabled" json:"enabled"`
	EwmaMs        float64    `gorm:"column:ewma_ms" json:"ewmaMs"`
	FailCount     int        `gorm:"column:fail_count" json:"failCount"`
	CircuitUntil  *time.Time `gorm:"column:circuit_until" json:"circuitUntil,omitempty"`
	CircuitOpen   bool       `gorm:"-" json:"circuitOpen"`
	LastHeadBlock int64      `gorm:"column:last_head_block" json:"lastHeadBlock"`
	LastError     string     `gorm:"column:last_error" json:"lastError"`
	UpdatedAt     time.Time  `gorm:"column:updated_at" json:"updatedAt"`
	CreatedAt     time.Time  `gorm:"column:created_at" json:"createdAt"`
}

func (ChainEndpoint) TableName() string {
	return pform.TableName("chain_endpoints")
}

func hydrateEndpoint(ep *ChainEndpoint) {
	if ep == nil {
		return
	}
	ep.CircuitOpen = ep.CircuitUntil != nil && ep.CircuitUntil.After(time.Now().UTC())
}

type ChainNameAlias struct {
	ID        int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID  int       `gorm:"column:tenant_id" json:"tenantId"`
	Name      string    `gorm:"column:name" json:"name"`
	Chain     string    `gorm:"column:chain" json:"chain"`
	Address   string    `gorm:"column:address" json:"address"`
	Source    string    `gorm:"column:source" json:"source"`
	CreatedAt time.Time `gorm:"column:created_at" json:"createdAt"`
}

func (ChainNameAlias) TableName() string {
	return pform.TableName("chain_name_aliases")
}

type ChainSandboxAsset struct {
	ID            int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID      int       `gorm:"column:tenant_id" json:"tenantId"`
	Chain         string    `gorm:"column:chain" json:"chain"`
	Contract      string    `gorm:"column:contract" json:"contract"`
	TokenID       string    `gorm:"column:token_id" json:"tokenId"`
	TokenStandard string    `gorm:"column:token_standard" json:"tokenStandard"`
	Owner         string    `gorm:"column:owner" json:"owner"`
	Balance       string    `gorm:"column:balance" json:"balance"`
	Decimals      int       `gorm:"column:decimals" json:"decimals"`
	UpdatedAt     time.Time `gorm:"column:updated_at" json:"updatedAt"`
	CreatedAt     time.Time `gorm:"column:created_at" json:"createdAt"`
}

func (ChainSandboxAsset) TableName() string {
	return pform.TableName("chain_sandbox_assets")
}

type ChainWatcher struct {
	ID                    int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID              int        `gorm:"column:tenant_id" json:"tenantId"`
	Name                  string     `gorm:"column:name" json:"name"`
	Chain                 string     `gorm:"column:chain" json:"chain"`
	ContractAddress       string     `gorm:"column:contract_address" json:"contractAddress"`
	EventSignature        string     `gorm:"column:event_signature" json:"eventSignature"`
	Topic0                string     `gorm:"column:topic0" json:"topic0"`
	ConfirmationsRequired int        `gorm:"column:confirmations_required" json:"confirmationsRequired"`
	LastSyncedBlock       int64      `gorm:"column:last_synced_block" json:"lastSyncedBlock"`
	Enabled               bool       `gorm:"column:enabled" json:"enabled"`
	LastSyncAt            *time.Time `gorm:"column:last_sync_at" json:"lastSyncAt,omitempty"`
	LastError             string     `gorm:"column:last_error" json:"lastError"`
	CreatedAt             time.Time  `gorm:"column:created_at" json:"createdAt"`
}

func (ChainWatcher) TableName() string {
	return pform.TableName("chain_watchers")
}

type ChainBlockCheckpoint struct {
	ID          int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID    int       `gorm:"column:tenant_id" json:"tenantId"`
	Chain       string    `gorm:"column:chain" json:"chain"`
	BlockNumber int64     `gorm:"column:block_number" json:"blockNumber"`
	BlockHash   string    `gorm:"column:block_hash" json:"blockHash"`
	ParentHash  string    `gorm:"column:parent_hash" json:"parentHash"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"createdAt"`
}

func (ChainBlockCheckpoint) TableName() string {
	return pform.TableName("chain_block_checkpoints")
}

type ChainEvent struct {
	ID              int64          `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID        int            `gorm:"column:tenant_id" json:"tenantId"`
	WatcherID       int64          `gorm:"column:watcher_id" json:"watcherId"`
	Chain           string         `gorm:"column:chain" json:"chain"`
	BlockNumber     int64          `gorm:"column:block_number" json:"blockNumber"`
	BlockHash       string         `gorm:"column:block_hash" json:"blockHash"`
	TxHash          string         `gorm:"column:tx_hash" json:"txHash"`
	LogIndex        int            `gorm:"column:log_index" json:"logIndex"`
	ContractAddress string         `gorm:"column:contract_address" json:"contractAddress"`
	Topic0          string         `gorm:"column:topic0" json:"topic0"`
	TopicsJSON      string         `gorm:"column:topics_json" json:"topicsJson"`
	Topics          []string       `gorm:"-" json:"topics"`
	DataHex         string         `gorm:"column:data_hex" json:"dataHex"`
	DecodedJSON     string         `gorm:"column:decoded_json" json:"decodedJson"`
	Decoded         map[string]any `gorm:"-" json:"decoded"`
	Status          string         `gorm:"column:status" json:"status"`
	CreatedAt       time.Time      `gorm:"column:created_at" json:"createdAt"`
}

func (ChainEvent) TableName() string {
	return pform.TableName("chain_events")
}

func hydrateEvent(ev *ChainEvent) {
	if ev == nil {
		return
	}
	var topics []string
	if strings.TrimSpace(ev.TopicsJSON) != "" {
		_ = json.Unmarshal([]byte(ev.TopicsJSON), &topics)
	}
	if topics == nil {
		topics = []string{}
	}
	ev.Topics = topics

	var decoded map[string]any
	if strings.TrimSpace(ev.DecodedJSON) != "" {
		_ = json.Unmarshal([]byte(ev.DecodedJSON), &decoded)
	}
	if decoded == nil {
		decoded = map[string]any{}
	}
	ev.Decoded = decoded
}

// NetworkSpec describes a built-in PlatFarm supported blockchain network.
type NetworkSpec struct {
	Chain          string `json:"chain"`
	Name           string `json:"name"`
	Family         string `json:"family"`
	ChainID        int64  `json:"chainId"`
	NativeSymbol   string `json:"nativeSymbol"`
	NativeDecimals int    `json:"nativeDecimals"`
	DefaultRPC     string `json:"-"`
	BackupRPC      string `json:"-"`
}

var builtinNetworks = []NetworkSpec{
	{
		Chain:          "ethereum",
		Name:           "Ethereum Mainnet",
		Family:         "evm",
		ChainID:        1,
		NativeSymbol:   "ETH",
		NativeDecimals: 18,
		DefaultRPC:     "https://ethereum-rpc.publicnode.com",
		BackupRPC:      "https://eth.llamarpc.com",
	},
	{
		Chain:          "base",
		Name:           "Base Mainnet",
		Family:         "evm",
		ChainID:        8453,
		NativeSymbol:   "ETH",
		NativeDecimals: 18,
		DefaultRPC:     "https://mainnet.base.org",
		BackupRPC:      "https://base-rpc.publicnode.com",
	},
	{
		Chain:          "arbitrum",
		Name:           "Arbitrum One",
		Family:         "evm",
		ChainID:        42161,
		NativeSymbol:   "ETH",
		NativeDecimals: 18,
		DefaultRPC:     "https://arb1.arbitrum.io/rpc",
		BackupRPC:      "https://arbitrum-one-rpc.publicnode.com",
	},
	{
		Chain:          "optimism",
		Name:           "OP Mainnet",
		Family:         "evm",
		ChainID:        10,
		NativeSymbol:   "ETH",
		NativeDecimals: 18,
		DefaultRPC:     "https://mainnet.optimism.io",
		BackupRPC:      "https://optimism-rpc.publicnode.com",
	},
	{
		Chain:          "polygon",
		Name:           "Polygon PoS",
		Family:         "evm",
		ChainID:        137,
		NativeSymbol:   "POL",
		NativeDecimals: 18,
		DefaultRPC:     "https://polygon-bor-rpc.publicnode.com",
	},
	{
		Chain:          "bsc",
		Name:           "BNB Smart Chain",
		Family:         "evm",
		ChainID:        56,
		NativeSymbol:   "BNB",
		NativeDecimals: 18,
		DefaultRPC:     "https://bsc-dataseed.binance.org",
		BackupRPC:      "https://bsc-rpc.publicnode.com",
	},
	{
		Chain:          "solana",
		Name:           "Solana Mainnet-Beta",
		Family:         "solana",
		ChainID:        0,
		NativeSymbol:   "SOL",
		NativeDecimals: 9,
		DefaultRPC:     "https://api.mainnet-beta.solana.com",
		BackupRPC:      "https://solana-rpc.publicnode.com",
	},
	{
		Chain:          "sandbox",
		Name:           "PlatFarm Deterministic Sandbox",
		Family:         "evm",
		ChainID:        31337,
		NativeSymbol:   "ETH",
		NativeDecimals: 18,
		DefaultRPC:     "sandbox://in-memory",
	},
}

func lookupNetworkSpec(chain string) (NetworkSpec, bool) {
	c := strings.ToLower(strings.TrimSpace(chain))
	for _, n := range builtinNetworks {
		if n.Chain == c {
			return n, true
		}
	}
	return NetworkSpec{}, false
}

// seedBuiltinDefaults populates idempotent platform-level (tenant_id=0) endpoints,
// deterministic sandbox assets, and default Web3 name aliases.
func seedBuiltinDefaults(db *gorm.DB) error {
	now := time.Now().UTC()

	for _, netSpec := range builtinNetworks {
		primary := ChainEndpoint{
			TenantID:      0,
			Chain:         netSpec.Chain,
			Family:        netSpec.Family,
			ChainID:       netSpec.ChainID,
			Name:          netSpec.Name + " Primary",
			RPCURL:        netSpec.DefaultRPC,
			Priority:      100,
			Enabled:       true,
			LastHeadBlock: 0,
			UpdatedAt:     now,
			CreatedAt:     now,
		}
		if netSpec.Chain == "sandbox" {
			primary.LastHeadBlock = 128
		}
		if err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "chain"}, {Name: "rpc_url"}},
			DoNothing: true,
		}).Create(&primary).Error; err != nil {
			return err
		}
		if netSpec.BackupRPC != "" {
			backup := ChainEndpoint{
				TenantID:  0,
				Chain:     netSpec.Chain,
				Family:    netSpec.Family,
				ChainID:   netSpec.ChainID,
				Name:      netSpec.Name + " Failover",
				RPCURL:    netSpec.BackupRPC,
				Priority:  200,
				Enabled:   true,
				UpdatedAt: now,
				CreatedAt: now,
			}
			if err := db.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "chain"}, {Name: "rpc_url"}},
				DoNothing: true,
			}).Create(&backup).Error; err != nil {
				return err
			}
		}
	}

	// Seed deterministic sandbox & Solana directory aliases
	defaultAliases := []ChainNameAlias{
		{
			TenantID:  0,
			Name:      "vitalik.eth",
			Chain:     "sandbox",
			Address:   "0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045",
			Source:    "sandbox-directory",
			CreatedAt: now,
		},
		{
			TenantID:  0,
			Name:      "treasury.pf.eth",
			Chain:     "sandbox",
			Address:   "0x71C7656EC7ab88b098defB751B7401B5f6d8976F",
			Source:    "sandbox-directory",
			CreatedAt: now,
		},
		{
			TenantID:  0,
			Name:      "alice.sol",
			Chain:     "solana",
			Address:   "11111111111111111111111111111111",
			Source:    "platform-directory",
			CreatedAt: now,
		},
	}
	for i := range defaultAliases {
		if err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "name"}, {Name: "chain"}},
			DoNothing: true,
		}).Create(&defaultAliases[i]).Error; err != nil {
			return err
		}
	}

	// Seed deterministic sandbox assets (native ETH, ERC-20 USDC, ERC-721 Genesis Pass #8888, ERC-1155 Badge #1)
	const (
		vitalikLower  = "0xd8da6bf26964af9d7eed9e03e53415d37aa96045"
		nftPassLower  = "0xbc4ca0eda7647a8ab7c2061c2e118a18a936f13d"
		usdcMockLower = "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"
		badge1155     = "0x495f947276749ce646f68ac8c248420045cb7b5e"
	)
	defaultSandboxAssets := []ChainSandboxAsset{
		{
			TenantID:      0,
			Chain:         "sandbox",
			Contract:      "",
			TokenID:       "",
			TokenStandard: "native",
			Owner:         vitalikLower,
			Balance:       "42000000000000000000", // 42 ETH
			Decimals:      18,
			UpdatedAt:     now,
			CreatedAt:     now,
		},
		{
			TenantID:      0,
			Chain:         "sandbox",
			Contract:      usdcMockLower,
			TokenID:       "",
			TokenStandard: "erc20",
			Owner:         vitalikLower,
			Balance:       "25000000000", // 25,000 USDC (6 decimals)
			Decimals:      6,
			UpdatedAt:     now,
			CreatedAt:     now,
		},
		{
			TenantID:      0,
			Chain:         "sandbox",
			Contract:      nftPassLower,
			TokenID:       "8888",
			TokenStandard: "erc721",
			Owner:         vitalikLower,
			Balance:       "1",
			Decimals:      0,
			UpdatedAt:     now,
			CreatedAt:     now,
		},
		{
			TenantID:      0,
			Chain:         "sandbox",
			Contract:      badge1155,
			TokenID:       "1",
			TokenStandard: "erc1155",
			Owner:         vitalikLower,
			Balance:       "5",
			Decimals:      0,
			UpdatedAt:     now,
			CreatedAt:     now,
		},
	}
	for i := range defaultSandboxAssets {
		if err := db.Clauses(clause.OnConflict{
			Columns: []clause.Column{
				{Name: "tenant_id"},
				{Name: "chain"},
				{Name: "contract"},
				{Name: "token_id"},
				{Name: "owner"},
			},
			DoNothing: true,
		}).Create(&defaultSandboxAssets[i]).Error; err != nil {
			return err
		}
	}
	return nil
}
