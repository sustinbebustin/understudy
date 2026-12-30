package config

// Setting is one scalar setting serve reads from a flag, the environment
// and the file, in that order of precedence. The file key is the flag name
// in camelCase, or a dotted path for a setting the file holds nested in its
// section: iam.enforce sits beside iam.assumeRole, and
// sns.httpDelivery.allow is {"sns": {"httpDelivery": {"allow": ...}}}.
type Setting struct {
	// Key is the setting's file key.
	Key string
	// Flag is the flag name without dashes; empty when the setting has no
	// flag, as for the admin token, which a command line would leak.
	Flag string
	// Env is the environment variable.
	Env string
	// Value is the placeholder help shows for the setting's value, such as
	// ADDR; empty for a switch, a flag that takes no value.
	Value string
	// Usage says what the setting does, its values and its default.
	Usage string
}

// Switch reports whether the setting's flag takes no value.
func (s Setting) Switch() bool { return s.Value == "" }

// Names of the settings outside the table: the config file's flag and
// variable, the CLI's endpoint variable, and the Docker CLI's variables:
// DOCKER_HOST, else DOCKER_CONTEXT's context, is the default Docker
// setting, and the TLS ones say how to reach a tcp:// daemon. ListenEnv is
// the listen setting's variable, which the CLI also reads to find a server
// beside it.
const (
	ConfigFlag         = "config"
	ConfigEnv          = "UNDERSTUDY_CONFIG"
	DefaultConfigFile  = "understudy.json"
	EndpointEnv        = "UNDERSTUDY_ENDPOINT"
	ListenEnv          = "UNDERSTUDY_LISTEN"
	DockerHostEnv      = "DOCKER_HOST"
	DockerContextEnv   = "DOCKER_CONTEXT"
	DockerTLSVerifyEnv = "DOCKER_TLS_VERIFY"
	DockerCertPathEnv  = "DOCKER_CERT_PATH"
	DockerConfigEnv    = "DOCKER_CONFIG"
)

// AWSAPIFlag accepts serving the AWS API beyond loopback behind the admin
// token, which guards only the admin API.
const AWSAPIFlag = "allow-unauthenticated-aws-api"

// Setting keys.
const (
	keyListen        = "listen"
	keyAdminToken    = "adminToken"
	keyListenAuth    = "listenAuth"
	keyAWSAPI        = "allowUnauthenticatedAwsApi"
	keyTLS           = "tls"
	keyTLSListen     = "tlsListen"
	keyPersist       = "persist"
	keyPersistEvery  = "persistEvery"
	keyLoadSnapshot  = "loadSnapshot"
	keySnapshotMax   = "snapshotMaxBytes"
	keySeed          = "seed"
	keyClock         = "clock"
	keyClockScale    = "clockScale"
	keySigV4         = "sigv4"
	keyIAMEnforce    = "iam.enforce"
	keyIAMAssumeRole = "iam.assumeRole"
	keySNSAllow      = "sns.httpDelivery.allow"
	keySNSCABundle   = "sns.httpDelivery.caBundle"
	keyDocker        = "docker"
	keyDockerLabels  = "dockerLabels"
	keyReadyFile     = "readyFile"
	keyLogFormat     = "logFormat"
	keyLogLevel      = "logLevel"
)

// Settings lists every scalar setting in the order help shows them.
func Settings() []Setting {
	return []Setting{
		{Key: keyListen, Flag: "listen", Env: ListenEnv, Value: "ADDR", Usage: "address to listen on; port 0 picks a free port (default 127.0.0.1:4566, or 0.0.0.0:4566 inside a container with its own network, outside Kubernetes)"},
		{Key: keyAdminToken, Env: "UNDERSTUDY_ADMIN_TOKEN", Value: "TOKEN", Usage: "bearer token every admin call must carry; required to listen beyond loopback on a host, with host networking or in a Kubernetes pod, where it must be at least 16 characters. It guards the admin API under /_understudy/ only"},
		{Key: keyListenAuth, Flag: "listen-auth", Env: "UNDERSTUDY_LISTEN_AUTH", Value: "MODE", Usage: "what guards a listener beyond loopback: token, or container-published inside a container with its own network, outside Kubernetes (default container-published there, else token)"},
		{Key: keyAWSAPI, Flag: AWSAPIFlag, Env: "UNDERSTUDY_ALLOW_UNAUTHENTICATED_AWS_API", Usage: "serve the AWS API to every peer that reaches a listener guarded by the admin token; the token guards only /_understudy/, and every client may sign with the public dummy pair test/test, which verifies even under --sigv4 verify, so such a peer can read every secret and object and run any image as a Lambda function. Required with the token beyond loopback"},
		{Key: keyTLS, Flag: "tls", Env: "UNDERSTUDY_TLS", Usage: "also serve HTTPS with a certificate from a local CA for localhost, *.localhost, 127.0.0.1 and ::1"},
		{Key: keyTLSListen, Flag: "tls-listen", Env: "UNDERSTUDY_TLS_LISTEN", Value: "ADDR", Usage: "address of the TLS listener; implies --tls (default the listen address at port 4567, or port 0 when listening on port 0)"},
		{Key: keyPersist, Flag: "persist", Env: "UNDERSTUDY_PERSIST", Value: "DIR", Usage: "directory state persists in across restarts (default none: state is in memory only). A running clock resumes at wall time, or at its saved instant when that is later; a frozen or scaled one resumes from its saved instant"},
		{Key: keyPersistEvery, Flag: "persist-every", Env: "UNDERSTUDY_PERSIST_EVERY", Value: "DURATION", Usage: "wall time between checkpoints while state changed, with --persist (default 30s)"},
		{Key: keyLoadSnapshot, Flag: "load-snapshot", Env: "UNDERSTUDY_LOAD_SNAPSHOT", Value: "FILE", Usage: "snapshot archive to load at start, over any state --persist restored"},
		{Key: keySnapshotMax, Flag: "snapshot-max-bytes", Env: "UNDERSTUDY_SNAPSHOT_MAX_BYTES", Value: "BYTES", Usage: "largest snapshot archive, counted decompressed, that save, load, upload and --persist accept, from 1048576 (1 MiB) to 4294967296 (4 GiB) (default 1073741824)"},
		{Key: keySeed, Flag: "seed", Env: "UNDERSTUDY_SEED", Value: "N", Usage: "seed for reproducible ids, an unsigned integer (default random)"},
		{Key: keyClock, Flag: "clock", Env: "UNDERSTUDY_CLOCK", Value: "MODE", Usage: "how the emulator clock starts: running, frozen, or frozen@<RFC 3339 time> (default running)"},
		{Key: keyClockScale, Flag: "clock-scale", Env: "UNDERSTUDY_CLOCK_SCALE", Value: "FACTOR", Usage: "run the clock this many emulator seconds per wall second from start, above 0 and at most 10000; not with a frozen --clock (default 1)"},
		{Key: keySigV4, Flag: "sigv4", Env: "UNDERSTUDY_SIGV4", Value: "MODE", Usage: "signature checking: parse (default) reads credentials only; verify refuses a bad signature, an unknown key, a missing or expired session token, and expires presigned URLs on the emulator clock"},
		{Key: keyIAMEnforce, Flag: "iam-enforce", Env: "UNDERSTUDY_IAM_ENFORCE", Value: "MODE", Usage: "IAM enforcement: off (default) records which actions each principal uses and enforces nothing; advise evaluates every call and journals an advisory for each denial AWS would issue, answering as off does; enforce answers those denials"},
		{Key: keyIAMAssumeRole, Flag: "iam-assume-role", Env: "UNDERSTUDY_IAM_ASSUME_ROLE", Value: "MODE", Usage: "AssumeRole of a role IAM does not hold: strict (default) refuses it with AccessDenied, as AWS does; lenient mints a session for any well-formed role ARN. Under iam.enforce enforce such a role is denied at authorization whatever this says"},
		{
			Key: keySNSAllow, Flag: "sns-http-delivery-allow", Env: "UNDERSTUDY_SNS_HTTP_DELIVERY_ALLOW", Value: "HOST:PORT,...",
			Usage: "hosts SNS delivers http and https subscriptions to, as comma-separated host:port entries: the host localhost, an IP literal ([v6] for IPv6) or a DNS name, " +
				"the port 1-65535 or * (default none: nothing is delivered). AWS hosts, link-local and metadata addresses and understudy's own listeners are refused whatever the list says",
		},
		{
			Key: keySNSCABundle, Flag: "sns-http-delivery-ca-bundle", Env: "UNDERSTUDY_SNS_HTTP_DELIVERY_CA_BUNDLE", Value: "FILE",
			Usage: "PEM file of CA certificates an https subscription endpoint may chain to, beside the system roots (default none)",
		},
		{Key: keyDocker, Flag: "docker", Env: "UNDERSTUDY_DOCKER", Value: "URL", Usage: "Docker Engine for Lambda and DynamoDB Local: unix://<socket>, tcp://<host>:<port> (TLS when DOCKER_TLS_VERIFY is set, with ca.pem, cert.pem and key.pem from DOCKER_CERT_PATH), or disabled (default DOCKER_HOST, else the current Docker context's endpoint, else unix:///var/run/docker.sock)"},
		{Key: keyDockerLabels, Flag: "docker-labels", Env: "UNDERSTUDY_DOCKER_LABELS", Value: "JSON", Usage: `labels added to every container understudy creates, function environments and DynamoDB Local, as a JSON object of string values, such as {"org.testcontainers.session-id":"<id>"} so a Testcontainers reaper also removes them; keys under understudy.dev/ are understudy's own and refused (default none)`},
		{Key: keyReadyFile, Flag: "ready-file", Env: "UNDERSTUDY_READY_FILE", Value: "FILE", Usage: "file to write {\"endpoint\", \"pid\"} to once listening"},
		{Key: keyLogFormat, Flag: "log-format", Env: "UNDERSTUDY_LOG_FORMAT", Value: "FORMAT", Usage: "log format: text or json (default text)"},
		{Key: keyLogLevel, Flag: "log-level", Env: "UNDERSTUDY_LOG_LEVEL", Value: "LEVEL", Usage: "log level: debug, info, warn or error (default info)"},
	}
}
