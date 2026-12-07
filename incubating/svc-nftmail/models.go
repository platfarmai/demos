package main

import (
	"time"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

// NFTCollection maps a short collection slug (e.g. "bayc") to an on-chain NFT contract.
type NFTCollection struct {
	ID              int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID        int       `gorm:"column:tenant_id;not null;default:1" json:"tenantId"`
	Slug            string    `gorm:"column:slug;size:64;not null" json:"slug"`
	Name            string    `gorm:"column:name;size:128;not null" json:"name"`
	Chain           string    `gorm:"column:chain;size:32;not null;default:ethereum" json:"chain"`
	ContractAddress string    `gorm:"column:contract_address;size:128;not null" json:"contractAddress"`
	TokenStandard   string    `gorm:"column:token_standard;size:32;not null;default:erc721" json:"tokenStandard"`
	Description     string    `gorm:"column:description;size:512;not null;default:''" json:"description"`
	CreatedBy       int       `gorm:"column:created_by;not null;default:0" json:"createdBy"`
	CreatedAt       time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt       time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (NFTCollection) TableName() string {
	return pform.TableName("nftmail_collections")
}

// WalletIdentity binds a non-custodial EVM or Solana wallet address and E2EE P-256 public key to a PlatFarm user.
type WalletIdentity struct {
	ID             int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID       int       `gorm:"column:tenant_id;not null;default:1" json:"tenantId"`
	UserID         int       `gorm:"column:user_id;not null" json:"userId"`
	WalletAddress  string    `gorm:"column:wallet_address;size:128;not null" json:"walletAddress"`
	DisplayAddress string    `gorm:"column:display_address;size:128;not null;default:''" json:"displayAddress"`
	ChainFamily    string    `gorm:"column:chain_family;size:32;not null;default:evm" json:"chainFamily"`
	ENSName        string    `gorm:"column:ens_name;size:128;not null;default:''" json:"ensName"`
	EncPublicKey   string    `gorm:"column:enc_public_key;type:text;not null;default:''" json:"encPublicKey"`
	EncKeyAlg      string    `gorm:"column:enc_key_alg;size:64;not null;default:ECDH-P256-SPKI" json:"encKeyAlg"`
	VerifiedVia    string    `gorm:"column:verified_via;size:32;not null;default:jwt" json:"verifiedVia"`
	CreatedAt      time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt      time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (WalletIdentity) TableName() string {
	return pform.TableName("nftmail_identities")
}

// MailPolicy defines recipient Token-Gated free-pass and Stranger Micro-Postage staking rules.
type MailPolicy struct {
	ID                     int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID               int       `gorm:"column:tenant_id;not null;default:1" json:"tenantId"`
	OwnerUserID            int       `gorm:"column:owner_user_id;not null;default:0" json:"ownerUserId"`
	TargetHandle           string    `gorm:"column:target_handle;size:192;not null" json:"targetHandle"`
	GateChain              string    `gorm:"column:gate_chain;size:32;not null;default:''" json:"gateChain"`
	GateContract           string    `gorm:"column:gate_contract;size:128;not null;default:''" json:"gateContract"`
	GateTokenStandard      string    `gorm:"column:gate_token_standard;size:32;not null;default:erc721" json:"gateTokenStandard"`
	GateMinBalance         string    `gorm:"column:gate_min_balance;size:78;not null;default:'1'" json:"gateMinBalance"`
	StrangerPostageCredits int64     `gorm:"column:stranger_postage_credits;not null;default:0" json:"strangerPostageCredits"`
	StrictPostTransfer     bool      `gorm:"column:strict_post_transfer;not null;default:true" json:"strictPostTransfer"`
	CreatedAt              time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt              time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (MailPolicy) TableName() string {
	return pform.TableName("nftmail_policies")
}

// MailMessage stores E2EE ciphertext metadata (inline or offloaded to svc-file) for wallet or dynamic NFT mailboxes.
type MailMessage struct {
	ID                      int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID                int        `gorm:"column:tenant_id;not null;default:1" json:"tenantId"`
	MessageUID              string     `gorm:"column:message_uid;size:64;not null" json:"messageUid"`
	SenderUserID            int        `gorm:"column:sender_user_id;not null;default:0" json:"senderUserId"`
	SenderTenantID          int        `gorm:"column:sender_tenant_id;not null;default:1" json:"senderTenantId"`
	SenderWallet            string     `gorm:"column:sender_wallet;size:128;not null" json:"senderWallet"`
	SenderSignature         string     `gorm:"column:sender_signature;type:text;not null;default:''" json:"senderSignature,omitempty"`
	RecipientKind           string     `gorm:"column:recipient_kind;size:16;not null" json:"recipientKind"`
	RecipientHandle         string     `gorm:"column:recipient_handle;size:192;not null" json:"recipientHandle"`
	RecipientWalletSnapshot string     `gorm:"column:recipient_wallet_snapshot;size:128;not null;default:''" json:"recipientWalletSnapshot,omitempty"`
	PersonalLocked          bool       `gorm:"column:personal_locked;not null;default:false" json:"personalLocked"`
	NFTChain                string     `gorm:"column:nft_chain;size:32;not null;default:''" json:"nftChain,omitempty"`
	NFTContract             string     `gorm:"column:nft_contract;size:128;not null;default:''" json:"nftContract,omitempty"`
	NFTTokenID              string     `gorm:"column:nft_token_id;size:128;not null;default:''" json:"nftTokenId,omitempty"`
	NFTTokenStandard        string     `gorm:"column:nft_token_standard;size:32;not null;default:''" json:"nftTokenStandard,omitempty"`
	Subject                 string     `gorm:"column:subject;size:512;not null;default:''" json:"subject"`
	EncryptionMode          string     `gorm:"column:encryption_mode;size:32;not null;default:e2ee_p256_aesgcm" json:"encryptionMode"`
	EphemeralPubKey         string     `gorm:"column:ephemeral_pub_key;type:text;not null;default:''" json:"ephemeralPubKey,omitempty"`
	IVHex                   string     `gorm:"column:iv_hex;size:128;not null;default:''" json:"ivHex,omitempty"`
	CiphertextInline        string     `gorm:"column:ciphertext_inline;type:text;not null;default:''" json:"ciphertext"`
	AADHex                  string     `gorm:"column:aad_hex;type:text;not null;default:''" json:"aadHex,omitempty"`
	BodyFileID              int64      `gorm:"column:body_file_id;not null;default:0" json:"bodyFileId,omitempty"`
	BodySize                int        `gorm:"column:body_size;not null;default:0" json:"bodySize"`
	Folder                  string     `gorm:"column:folder;size:32;not null;default:inbox" json:"folder"`
	PostageCredits          int64      `gorm:"column:postage_credits;not null;default:0" json:"postageCredits"`
	PostageStatus           string     `gorm:"column:postage_status;size:32;not null;default:none" json:"postageStatus"`
	PostageHoldID           string     `gorm:"column:postage_hold_id;size:128;not null;default:''" json:"postageHoldId,omitempty"`
	GatePassed              bool       `gorm:"column:gate_passed;not null;default:false" json:"gatePassed"`
	ReadAt                  *time.Time `gorm:"column:read_at" json:"readAt,omitempty"`
	CreatedAt               time.Time  `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
}

func (MailMessage) TableName() string {
	return pform.TableName("nftmail_messages")
}

type repos struct {
	collections *pform.TenantRepo[NFTCollection]
	identities  *pform.TenantRepo[WalletIdentity]
	policies    *pform.TenantRepo[MailPolicy]
	messages    *pform.TenantRepo[MailMessage]
}

func newRepos(db *gorm.DB) *repos {
	return &repos{
		collections: pform.NewTenantRepo[NFTCollection](db),
		identities:  pform.NewTenantRepo[WalletIdentity](db),
		policies:    pform.NewTenantRepo[MailPolicy](db),
		messages:    pform.NewTenantRepo[MailMessage](db),
	}
}
