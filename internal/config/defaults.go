package config

import (
	"log/slog"
	"net/netip"
	"time"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/basedomain"
)

// Defaults worth defending (ARCHITECTURE.md 18): port 4566 and account
// 000000000000, so existing AWS_ENDPOINT_URL=http://localhost:4566 setups
// work unchanged. The component limits repeat the defaults of the packages
// that apply them (lambda/pool, journal, dynamodb/ddblocal).
const (
	DefaultPort             = 4566
	DefaultTLSPort          = 4567
	DefaultSaveEvery        = 30 * time.Second
	DefaultStartConcurrency = 16
	DefaultMaxEnvironments  = 64
	DefaultIdleTimeout      = 10 * time.Minute
	DefaultJournalCapacity  = 100_000
	DefaultJournalMaxBytes  = 128 << 20
	DefaultDynamoDBMemory   = 1 << 30
	DefaultDockerSocket     = "/var/run/docker.sock"
	// MaxClockScale bounds Scaled.Factor, as the admin clock op does.
	MaxClockScale = 10000
	// DefaultSnapshotMaxBytes caps every snapshot archive, counted
	// decompressed (ARCHITECTURE.md 13).
	DefaultSnapshotMaxBytes = 1 << 30
	// SnapshotMaxBytesCeiling is the largest snapshotMaxBytes accepted, and
	// the cap snapshot inspect and diff read with, so they read every
	// archive a server writes. snapshot.Read holds a whole archive in
	// memory, which is what bounds it.
	SnapshotMaxBytesCeiling = 4 << 30
	// snapshotMaxBytesFloor is the smallest snapshotMaxBytes accepted.
	snapshotMaxBytesFloor = 1 << 20
)

// DefaultBaseDomains are the S3 base domains every configuration has.
func DefaultBaseDomains() []basedomain.Domain {
	return []basedomain.Domain{newBaseDomain("localhost"), newBaseDomain("s3.localhost")}
}

// Defaults is the configuration with nothing set: 0.0.0.0:4566 with the
// published port as the exposure control in a container with its own
// network namespace (ARCHITECTURE.md 22), else loopback 127.0.0.1:4566.
func Defaults(p Placement) Config {
	var listen Listen = Loopback{Addr: netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), DefaultPort)}
	if _, ok := p.(InContainer); ok {
		listen = Exposed{Addr: netip.AddrPortFrom(netip.IPv4Unspecified(), DefaultPort), Auth: ContainerPublished{}}
	}
	return Config{
		Listen:       listen,
		TLS:          TLSOff{},
		Persistence:  Ephemeral{},
		Snapshot:     Snapshot{MaxBytes: DefaultSnapshotMaxBytes},
		SigV4:        ParseOnly,
		Clock:        Running{},
		Accounts:     Accounts{Default: aws.DefaultAccount()},
		Docker:       DockerSocket{Path: DefaultDockerSocket},
		DockerOrigin: DockerFromDefault{},
		S3: S3{
			BaseDomains: DefaultBaseDomains(),
			CrossRegion: CrossRegionAWS,
		},
		Lambda: Lambda{
			Network:          NetworkAuto{},
			StartConcurrency: DefaultStartConcurrency,
			IdleTimeout:      DefaultIdleTimeout,
			MaxEnvironments:  DefaultMaxEnvironments,
			StateTransitions: TransitionsFinal,
			Architecture:     ArchitectureStrict,
		},
		SQS:      SQS{DeletedRecently: DeletedRecentlyIgnore},
		IAM:      IAM{AssumeRole: AssumeRoleStrict},
		DynamoDB: DynamoDB{Mode: DynamoDBEnabled{}, MemoryLimit: DefaultDynamoDBMemory},
		Journal:  Journal{Capacity: DefaultJournalCapacity, MaxBytes: DefaultJournalMaxBytes},
		Log:      Log{Level: slog.LevelInfo, Format: LogText},
	}
}
