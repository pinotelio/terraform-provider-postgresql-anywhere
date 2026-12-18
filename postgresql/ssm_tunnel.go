package postgresql

// SSM tunnel support.
//
// This lets the provider reach a PostgreSQL endpoint (typically a private AWS
// RDS instance) that is only reachable from inside a VPC, by opening an AWS
// Systems Manager (SSM) "port forwarding to remote host" session through a
// bastion EC2 instance or a running ECS task with ECS Exec enabled. The tunnel runs inside the provider process and is tied
// to the connection lifecycle, so it does not require the external
// session-manager-plugin binary on the Terraform runner.
//
// High level flow:
//
//   1. Resolve AWS credentials (profile, assumed role, or the default chain,
//      which covers OIDC web-identity).
//   2. Discover the session target: an EC2 instance (explicit id, Name tag, or
//      an arbitrary tag map) via the EC2 API, or a running task of an ECS
//      service via the ECS API (target ecs:<cluster>_<task id>_<runtime id>).
//   3. Open a local TCP listener; the provider connects to 127.0.0.1:<localPort>
//      instead of the real RDS endpoint.
//   4. For every accepted local connection, call ssm:StartSession with the
//      AWS-StartPortForwardingSessionToRemoteHost document, open the returned
//      WebSocket data channel, perform the SSM agent handshake, and bridge bytes
//      in both directions until the local connection closes.
//
// The binary AgentMessage framing follows the AWS Session Manager message
// format. Set TF_LOG=DEBUG to see the tunnel's debug logging.

import (
	"container/list"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsConfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/gorilla/websocket"
	"github.com/xtaci/smux"
)

// SSMTunnelConfig holds the user-supplied inputs for the SSM tunnel.
type SSMTunnelConfig struct {
	Region       string            // AWS region the bastion / RDS live in (required)
	Profile      string            // optional shared-config profile
	AccessKey    string            // optional static access key id
	SecretKey    string            // optional static secret access key
	SessionToken string            // optional static session token
	RoleARN      string            // optional role to assume before opening the session
	InstanceID   string            // explicit bastion instance id (takes precedence)
	InstanceName string            // shortcut for tag:Name discovery
	InstanceTags map[string]string // arbitrary tag=value discovery filters
	ECSCluster   string            // ECS cluster name or ARN (with ECSService)
	ECSService   string            // ECS service whose running tasks are the targets
	ECSContainer string            // container to exec into; empty => first running one
	RemoteHost   string            // the real RDS endpoint to forward to
	RemotePort   int               // the real RDS port to forward to
	LocalPort    int               // local port to listen on (0 => OS-chosen)
}

// SSMTunnel is a running tunnel: a local TCP listener that multiplexes every
// connection over a single shared SSM port-forwarding session using smux. The
// session is established on first use and re-established only when it breaks, so
// rapid open/close churn and concurrent connections no longer each spin up (and
// corrupt) their own SSM session.
type SSMTunnel struct {
	cfg        SSMTunnelConfig
	instanceID string // SSM session target: an instance id or ecs:<cluster>_<task>_<runtime>
	ssmClient  *ssm.Client
	discover   func(context.Context) ([]string, error) // nil when the instance id is explicit
	listener   net.Listener
	localHost  string
	localPort  int

	sessMu    sync.Mutex
	session   *smux.Session   // shared; nil until first use / after a failure
	dc        *ssmDataChannel // data channel backing session
	sessionID string
	connected bool // a session has been established before

	closeOnce sync.Once
	closed    chan struct{}
}

// LocalHost returns the loopback host the provider should connect to.
func (t *SSMTunnel) LocalHost() string { return t.localHost }

// LocalPort returns the local port the tunnel listens on.
func (t *SSMTunnel) LocalPort() int { return t.localPort }

// Close shuts the listener down and tears down the shared SSM session.
func (t *SSMTunnel) Close() error {
	var err error
	t.closeOnce.Do(func() {
		close(t.closed)
		t.sessMu.Lock()
		t.teardownLocked()
		t.sessMu.Unlock()
		if t.listener != nil {
			err = t.listener.Close()
		}
	})
	return err
}

// tunnelRegistry caches tunnels so that repeated Connect() calls for different
// databases reuse a single listener / bastion discovery per remote endpoint.
var (
	tunnelRegistryLock sync.Mutex
	tunnelRegistry     = map[string]*SSMTunnel{}
)

func (c *SSMTunnelConfig) registryKey() string {
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s|%d", c.Region, c.InstanceID, c.InstanceName,
		c.ECSCluster, c.ECSService, c.ECSContainer, c.RemoteHost, c.RemotePort)
}

// GetOrStartSSMTunnel returns an existing tunnel for the given config or starts
// a new one. The returned tunnel exposes a stable local address.
func GetOrStartSSMTunnel(cfg SSMTunnelConfig) (*SSMTunnel, error) {
	tunnelRegistryLock.Lock()
	defer tunnelRegistryLock.Unlock()

	key := cfg.registryKey()
	if t, ok := tunnelRegistry[key]; ok {
		return t, nil
	}

	t, err := startSSMTunnel(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	tunnelRegistry[key] = t
	return t, nil
}

func startSSMTunnel(ctx context.Context, cfg SSMTunnelConfig) (*SSMTunnel, error) {
	if cfg.Region == "" {
		return nil, fmt.Errorf("ssm tunnel: aws_ssm_region must be set")
	}
	if cfg.RemoteHost == "" {
		return nil, fmt.Errorf("ssm tunnel: remote host (RDS endpoint / host) must be set")
	}
	if cfg.RemotePort == 0 {
		cfg.RemotePort = 5432
	}

	if err := cfg.validateTarget(); err != nil {
		return nil, fmt.Errorf("ssm tunnel: %w", err)
	}

	awscfg, err := loadSSMAWSConfig(ctx, cfg.Region, cfg.Profile, cfg.RoleARN, cfg.AccessKey, cfg.SecretKey, cfg.SessionToken)
	if err != nil {
		return nil, fmt.Errorf("ssm tunnel: loading AWS config: %w", err)
	}

	var discover func(context.Context) ([]string, error)
	switch {
	case cfg.ECSService != "":
		ecsClient := ecs.NewFromConfig(awscfg)
		discover = func(ctx context.Context) ([]string, error) { return discoverECSTargets(ctx, ecsClient, cfg) }
	case cfg.InstanceID == "":
		ec2Client := ec2.NewFromConfig(awscfg)
		discover = func(ctx context.Context) ([]string, error) { return discoverBastionIDs(ctx, ec2Client, cfg) }
	}

	instanceID := cfg.InstanceID
	if discover != nil {
		ids, err := discover(ctx)
		if err != nil {
			return nil, fmt.Errorf("ssm tunnel: discovering target: %w", err)
		}
		if len(ids) > 1 {
			log.Printf("[WARN] ssm tunnel: %d targets matched, using %s", len(ids), ids[0])
		}
		instanceID = ids[0]
		log.Printf("[INFO] ssm tunnel: discovered target %s", instanceID)
	}

	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.LocalPort))
	if err != nil {
		return nil, fmt.Errorf("ssm tunnel: opening local listener: %w", err)
	}
	addr := listener.Addr().(*net.TCPAddr)

	t := &SSMTunnel{
		cfg:        cfg,
		instanceID: instanceID,
		ssmClient:  ssm.NewFromConfig(awscfg),
		discover:   discover,
		listener:   listener,
		localHost:  "127.0.0.1",
		localPort:  addr.Port,
		closed:     make(chan struct{}),
	}

	log.Printf("[INFO] ssm tunnel: listening on 127.0.0.1:%d -> %s:%d via %s (region %s)",
		t.localPort, cfg.RemoteHost, cfg.RemotePort, instanceID, cfg.Region)

	go t.acceptLoop()
	return t, nil
}

func (t *SSMTunnel) acceptLoop() {
	for {
		conn, err := t.listener.Accept()
		if err != nil {
			select {
			case <-t.closed:
				return
			default:
				log.Printf("[WARN] ssm tunnel: accept error: %v", err)
				return
			}
		}
		go t.handleConn(conn)
	}
}

// handleConn bridges one local connection to a fresh smux stream on the shared
// SSM session, opening (or re-opening) that session as needed.
func (t *SSMTunnel) handleConn(local net.Conn) {
	defer func() { _ = local.Close() }()

	stream, err := t.openStream()
	if err != nil {
		log.Printf("[WARN] ssm tunnel: could not open stream: %v", err)
		return
	}
	defer func() { _ = stream.Close() }()

	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(stream, local); done <- struct{}{} }()
	go func() { _, _ = io.Copy(local, stream); done <- struct{}{} }()
	select {
	case <-done:
	case <-t.closed:
	}
}

// openStream returns a new multiplexed stream on the shared SSM session. It
// establishes the session on first use and re-establishes it if it has died, so
// callers always get a working stream or an error. This is the "reuse one
// session, reconnect only when broken" model.
func (t *SSMTunnel) openStream() (*smux.Stream, error) {
	t.sessMu.Lock()
	defer t.sessMu.Unlock()

	if t.session == nil || t.session.IsClosed() {
		if err := t.establishLocked(); err != nil {
			return nil, err
		}
	}
	stream, err := t.session.OpenStream()
	if err != nil {
		// The session broke between the health check and OpenStream; rebuild once.
		log.Printf("[INFO] ssm tunnel: session unusable (%v), re-establishing", err)
		if err := t.establishLocked(); err != nil {
			return nil, err
		}
		return t.session.OpenStream()
	}
	return stream, nil
}

// establishLocked starts a fresh SSM session, performs the data-channel
// handshake, and layers an smux client over it. The caller holds sessMu.
func (t *SSMTunnel) establishLocked() error {
	t.teardownLocked()

	ctx := context.Background()
	if t.connected && t.discover != nil {
		// The instance or task may have been replaced since the last session.
		if ids, err := t.discover(ctx); err != nil {
			log.Printf("[WARN] ssm tunnel: rediscovering target: %v", err)
		} else if id := pickBastion(ids, t.instanceID); id != t.instanceID {
			log.Printf("[INFO] ssm tunnel: target changed from %s to %s", t.instanceID, id)
			t.instanceID = id
		}
	}
	out, err := t.ssmClient.StartSession(ctx, &ssm.StartSessionInput{
		Target:       aws.String(t.instanceID),
		DocumentName: aws.String("AWS-StartPortForwardingSessionToRemoteHost"),
		Parameters: map[string][]string{
			"host":       {t.cfg.RemoteHost},
			"portNumber": {strconv.Itoa(t.cfg.RemotePort)},
		},
	})
	if err != nil {
		return fmt.Errorf("StartSession: %w", err)
	}
	sessionID := aws.ToString(out.SessionId)

	ws, _, err := websocket.DefaultDialer.DialContext(ctx, aws.ToString(out.StreamUrl), nil)
	if err != nil {
		t.terminate(sessionID)
		return fmt.Errorf("websocket dial: %w", err)
	}

	pr, pw := io.Pipe()
	dc := newSSMDataChannel(ws, aws.ToString(out.TokenValue), pr, pw)
	if err := dc.open(); err != nil {
		_ = dc.close()
		t.terminate(sessionID)
		return fmt.Errorf("open data channel: %w", err)
	}
	if err := dc.start(); err != nil {
		_ = dc.close()
		t.terminate(sessionID)
		return fmt.Errorf("handshake: %w", err)
	}

	session, err := smux.Client(&dataChannelRWC{dc: dc}, smux.DefaultConfig())
	if err != nil {
		_ = dc.close()
		t.terminate(sessionID)
		return fmt.Errorf("smux client: %w", err)
	}

	t.session = session
	t.dc = dc
	t.sessionID = sessionID
	t.connected = true
	log.Printf("[INFO] ssm tunnel: established session %s (multiplexing connections)", sessionID)
	return nil
}

// teardownLocked closes the current smux session, data channel, and SSM session.
// The caller holds sessMu.
func (t *SSMTunnel) teardownLocked() {
	if t.session != nil {
		_ = t.session.Close()
		t.session = nil
	}
	if t.dc != nil {
		_ = t.dc.close()
		t.dc = nil
	}
	if t.sessionID != "" {
		t.terminate(t.sessionID)
		t.sessionID = ""
	}
}

func (t *SSMTunnel) terminate(sessionID string) {
	tctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, e := t.ssmClient.TerminateSession(tctx, &ssm.TerminateSessionInput{
		SessionId: aws.String(sessionID),
	}); e != nil {
		log.Printf("[DEBUG] ssm tunnel: TerminateSession %s: %v", sessionID, e)
	}
}

func loadSSMAWSConfig(ctx context.Context, region, profile, roleARN, accessKey, secretKey, sessionToken string) (aws.Config, error) {
	opts := []func(*awsConfig.LoadOptions) error{awsConfig.WithRegion(region)}
	if profile != "" {
		opts = append(opts, awsConfig.WithSharedConfigProfile(profile))
	}
	if accessKey != "" && secretKey != "" {
		opts = append(opts, awsConfig.WithCredentialsProvider(
			aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(accessKey, secretKey, sessionToken)),
		))
	}
	awscfg, err := awsConfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return aws.Config{}, err
	}

	if roleARN != "" {
		stsClient := sts.NewFromConfig(awscfg)
		creds, err := stsClient.AssumeRole(ctx, &sts.AssumeRoleInput{
			RoleArn:         aws.String(roleARN),
			RoleSessionName: aws.String("TerraformPostgresqlProviderSSM"),
		})
		if err != nil {
			return aws.Config{}, fmt.Errorf("could not assume role %s: %w", roleARN, err)
		}
		awscfg.Credentials = aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(
			aws.ToString(creds.Credentials.AccessKeyId),
			aws.ToString(creds.Credentials.SecretAccessKey),
			aws.ToString(creds.Credentials.SessionToken),
		))
	}
	return awscfg, nil
}

type ec2DescribeInstancesAPI interface {
	DescribeInstances(context.Context, *ec2.DescribeInstancesInput, ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
}

// validateTarget checks that exactly one kind of session target is configured.
func (c *SSMTunnelConfig) validateTarget() error {
	ec2Set := c.InstanceID != "" || c.InstanceName != "" || len(c.InstanceTags) > 0
	ecsSet := c.ECSCluster != "" || c.ECSService != "" || c.ECSContainer != ""
	switch {
	case ec2Set && ecsSet:
		return fmt.Errorf("set either instance_id/instance_name/instance_tags or ecs_cluster/ecs_service, not both")
	case ecsSet && (c.ECSCluster == "" || c.ECSService == ""):
		return fmt.Errorf("ecs_cluster and ecs_service must be set together")
	}
	return nil
}

type ecsTasksAPI interface {
	ListTasks(context.Context, *ecs.ListTasksInput, ...func(*ecs.Options)) (*ecs.ListTasksOutput, error)
	DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error)
}

// discoverECSTargets lists the SSM targets (ecs:<cluster>_<task id>_<runtime id>)
// of the service's running tasks whose container has a running ECS Exec agent.
func discoverECSTargets(ctx context.Context, client ecsTasksAPI, cfg SSMTunnelConfig) ([]string, error) {
	list, err := client.ListTasks(ctx, &ecs.ListTasksInput{
		Cluster:       aws.String(cfg.ECSCluster),
		ServiceName:   aws.String(cfg.ECSService),
		DesiredStatus: ecstypes.DesiredStatusRunning,
	})
	if err != nil {
		return nil, fmt.Errorf("ListTasks: %w", err)
	}
	if len(list.TaskArns) == 0 {
		return nil, fmt.Errorf("no running task in service %s", cfg.ECSService)
	}
	desc, err := client.DescribeTasks(ctx, &ecs.DescribeTasksInput{
		Cluster: aws.String(cfg.ECSCluster),
		Tasks:   list.TaskArns,
	})
	if err != nil {
		return nil, fmt.Errorf("DescribeTasks: %w", err)
	}

	cluster := arnName(cfg.ECSCluster)
	var targets []string
	for _, task := range desc.Tasks {
		if aws.ToString(task.LastStatus) != "RUNNING" {
			continue
		}
		if c := execContainer(task.Containers, cfg.ECSContainer); c != nil {
			targets = append(targets, fmt.Sprintf("ecs:%s_%s_%s", cluster, arnName(aws.ToString(task.TaskArn)), aws.ToString(c.RuntimeId)))
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no running task in service %s has a container with a running ECS Exec agent (is enable_execute_command on?)", cfg.ECSService)
	}
	return targets, nil
}

// execContainer returns the named container (or the first one) if it is running
// with a running ECS Exec agent, else nil.
func execContainer(containers []ecstypes.Container, name string) *ecstypes.Container {
	for i, c := range containers {
		if name != "" && aws.ToString(c.Name) != name {
			continue
		}
		if aws.ToString(c.LastStatus) != "RUNNING" || aws.ToString(c.RuntimeId) == "" {
			continue
		}
		for _, a := range c.ManagedAgents {
			if a.Name == ecstypes.ManagedAgentNameExecuteCommandAgent && aws.ToString(a.LastStatus) == "RUNNING" {
				return &containers[i]
			}
		}
	}
	return nil
}

// arnName returns the last path segment of an ARN, or s itself if it has none.
func arnName(s string) string {
	return s[strings.LastIndex(s, "/")+1:]
}

// discoverBastionIDs lists the running instances matching the discovery filters.
func discoverBastionIDs(ctx context.Context, client ec2DescribeInstancesAPI, cfg SSMTunnelConfig) ([]string, error) {
	filters := []ec2types.Filter{
		{Name: aws.String("instance-state-name"), Values: []string{"running"}},
	}
	if cfg.InstanceName != "" {
		filters = append(filters, ec2types.Filter{
			Name:   aws.String("tag:Name"),
			Values: []string{cfg.InstanceName},
		})
	}
	for k, v := range cfg.InstanceTags {
		filters = append(filters, ec2types.Filter{
			Name:   aws.String("tag:" + k),
			Values: []string{v},
		})
	}
	if len(filters) == 1 {
		return nil, fmt.Errorf("no target set: provide instance_id, instance_name, instance_tags, or ecs_cluster with ecs_service")
	}

	out, err := client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{Filters: filters})
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, r := range out.Reservations {
		for _, inst := range r.Instances {
			ids = append(ids, aws.ToString(inst.InstanceId))
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no running instance matched the discovery filters")
	}
	return ids, nil
}

// pickBastion keeps the current instance while it still matches, so a healthy
// bastion is not swapped needlessly; otherwise it takes the first match.
func pickBastion(ids []string, current string) string {
	for _, id := range ids {
		if id == current {
			return current
		}
	}
	return ids[0]
}

// ---------------------------------------------------------------------------
// SSM agent message (data channel) protocol
// ---------------------------------------------------------------------------

// Field offsets in the serialized AgentMessage (big-endian).
const (
	smHeaderLength         = 4
	smMessageTypeLength    = 32
	smSchemaVersionLength  = 4
	smCreatedDateLength    = 8
	smSequenceNumberLength = 8
	smFlagsLength          = 8
	smMessageIDLength      = 16
	smPayloadDigestLength  = 32
	smPayloadTypeLength    = 4
	smPayloadLengthLength  = 4

	smHLOffset             = 0
	smMessageTypeOffset    = smHLOffset + smHeaderLength                     // 4
	smSchemaVersionOffset  = smMessageTypeOffset + smMessageTypeLength       // 36
	smCreatedDateOffset    = smSchemaVersionOffset + smSchemaVersionLength   // 40
	smSequenceNumberOffset = smCreatedDateOffset + smCreatedDateLength       // 48
	smFlagsOffset          = smSequenceNumberOffset + smSequenceNumberLength // 56
	smMessageIDOffset      = smFlagsOffset + smFlagsLength                   // 64
	smPayloadDigestOffset  = smMessageIDOffset + smMessageIDLength           // 80
	smPayloadTypeOffset    = smPayloadDigestOffset + smPayloadDigestLength   // 112
	smPayloadLengthOffset  = smPayloadTypeOffset + smPayloadTypeLength       // 116
	smPayloadOffset        = smPayloadLengthOffset + smPayloadLengthLength   // 120
)

// AgentMessage message types.
const (
	smInputStreamData  = "input_stream_data"
	smOutputStreamData = "output_stream_data"
	smAcknowledge      = "acknowledge"
	smChannelClosed    = "channel_closed"
	smStartPublication = "start_publication"
	smPausePublication = "pause_publication"
)

// AgentMessage payload types.
const (
	smPayloadTypeOutput            uint32 = 1
	smPayloadTypeError             uint32 = 2
	smPayloadTypeHandshakeRequest  uint32 = 5
	smPayloadTypeHandshakeResponse uint32 = 6
	smPayloadTypeHandshakeComplete uint32 = 7
)

// flagSyn marks the first data message of a stream.
const flagSyn uint64 = 1

type agentMessage struct {
	MessageType    string
	SchemaVersion  uint32
	CreatedDate    uint64
	SequenceNumber int64
	Flags          uint64
	MessageID      [16]byte
	PayloadType    uint32
	Payload        []byte
}

func (m *agentMessage) serialize() []byte {
	payloadLen := uint32(len(m.Payload))
	buf := make([]byte, smPayloadOffset+int(payloadLen))

	binary.BigEndian.PutUint32(buf[smHLOffset:], uint32(smPayloadLengthOffset))

	mt := m.MessageType
	if len(mt) > smMessageTypeLength {
		mt = mt[:smMessageTypeLength]
	}
	// Message type is a fixed 32-byte, space-padded field.
	field := buf[smMessageTypeOffset : smMessageTypeOffset+smMessageTypeLength]
	copy(field, mt)
	for i := len(mt); i < smMessageTypeLength; i++ {
		field[i] = ' '
	}

	binary.BigEndian.PutUint32(buf[smSchemaVersionOffset:], m.SchemaVersion)
	binary.BigEndian.PutUint64(buf[smCreatedDateOffset:], m.CreatedDate)
	binary.BigEndian.PutUint64(buf[smSequenceNumberOffset:], uint64(m.SequenceNumber))
	binary.BigEndian.PutUint64(buf[smFlagsOffset:], m.Flags)
	// On the wire the MessageId is stored as [least-significant 8 bytes][most-
	// significant 8 bytes], swapped relative to the standard UUID byte order we
	// keep in memory. The agent matches ACKs by this id, so the halves must be
	// swapped or it never sees our acknowledgements and retransmits forever.
	copy(buf[smMessageIDOffset:smMessageIDOffset+8], m.MessageID[8:16])
	copy(buf[smMessageIDOffset+8:smMessageIDOffset+16], m.MessageID[0:8])

	digest := sha256.Sum256(m.Payload)
	copy(buf[smPayloadDigestOffset:smPayloadDigestOffset+smPayloadDigestLength], digest[:])

	binary.BigEndian.PutUint32(buf[smPayloadTypeOffset:], m.PayloadType)
	binary.BigEndian.PutUint32(buf[smPayloadLengthOffset:], payloadLen)
	copy(buf[smPayloadOffset:], m.Payload)
	return buf
}

func deserializeAgentMessage(buf []byte) (*agentMessage, error) {
	if len(buf) < smPayloadOffset {
		return nil, fmt.Errorf("message too short: %d bytes", len(buf))
	}
	m := &agentMessage{
		MessageType:    strings.TrimSpace(string(buf[smMessageTypeOffset : smMessageTypeOffset+smMessageTypeLength])),
		SchemaVersion:  binary.BigEndian.Uint32(buf[smSchemaVersionOffset:]),
		CreatedDate:    binary.BigEndian.Uint64(buf[smCreatedDateOffset:]),
		SequenceNumber: int64(binary.BigEndian.Uint64(buf[smSequenceNumberOffset:])),
		Flags:          binary.BigEndian.Uint64(buf[smFlagsOffset:]),
		PayloadType:    binary.BigEndian.Uint32(buf[smPayloadTypeOffset:]),
	}
	// Undo the on-wire MessageId half-swap (see serialize) so MessageID holds
	// the standard UUID byte order.
	copy(m.MessageID[0:8], buf[smMessageIDOffset+8:smMessageIDOffset+16])
	copy(m.MessageID[8:16], buf[smMessageIDOffset:smMessageIDOffset+8])

	payloadLen := int(binary.BigEndian.Uint32(buf[smPayloadLengthOffset:]))
	end := smPayloadOffset + payloadLen
	if payloadLen < 0 || end > len(buf) {
		return nil, fmt.Errorf("invalid payload length %d (buffer %d)", payloadLen, len(buf))
	}
	m.Payload = append([]byte(nil), buf[smPayloadOffset:end]...)
	return m, nil
}

// ssmDataChannel drives one WebSocket session: open -> handshake, then carries
// smux frames for the shared session that multiplexes every connection.
type ssmDataChannel struct {
	ws    *websocket.Conn
	token string
	write func([]byte) error // sends one binary frame; ws by default

	writeMu sync.Mutex
	seq     int64 // next outbound (client->agent) input_stream_data sequence

	expectedSeq int64                   // next expected inbound (agent->client) output_stream_data sequence
	incoming    map[int64]*agentMessage // inbound messages that arrived ahead of expectedSeq
	incomingCap int

	// Outbound input_stream_data awaiting the agent's acknowledgement, oldest
	// first, resent on timeout as the session-manager-plugin does.
	outMu          sync.Mutex
	outgoing       *list.List // of *pendingMessage
	outgoingCap    int
	rtt, rttVar    float64 // nanoseconds
	rto            time.Duration
	resendInterval time.Duration
	resendMax      int

	handshakeDone chan struct{}
	handshakeOnce sync.Once

	// Agent output payloads (smux frames) are written to pw by readLoop and read
	// back by the smux session through pr.
	pr *io.PipeReader
	pw *io.PipeWriter

	dead      chan struct{} // closed when readLoop exits
	deadErr   error         // why readLoop exited (read after dead is closed)
	closeOnce sync.Once
	stop      chan struct{} // closed by close; stops the resend loop
}

type pendingMessage struct {
	seq      int64
	raw      []byte
	sentAt   time.Time
	attempts int
}

// Retransmission settings, matching the session-manager-plugin.
const (
	ssmMessageBufferCap     = 10000
	ssmDefaultRTT           = 100 * time.Millisecond
	ssmDefaultRTO           = 200 * time.Millisecond
	ssmMaxRTO               = 1 * time.Second
	ssmClockGranularity     = 10 * time.Millisecond
	ssmResendInterval       = 100 * time.Millisecond
	ssmResendMaxAttempts    = 3000 // about 5 minutes
	ssmRTTGain, ssmRTTVGain = 1.0 / 8.0, 1.0 / 4.0
)

func newSSMDataChannel(ws *websocket.Conn, token string, pr *io.PipeReader, pw *io.PipeWriter) *ssmDataChannel {
	dc := &ssmDataChannel{
		ws:             ws,
		token:          token,
		handshakeDone:  make(chan struct{}),
		pr:             pr,
		pw:             pw,
		dead:           make(chan struct{}),
		stop:           make(chan struct{}),
		incoming:       map[int64]*agentMessage{},
		incomingCap:    ssmMessageBufferCap,
		outgoing:       list.New(),
		outgoingCap:    ssmMessageBufferCap,
		rtt:            float64(ssmDefaultRTT),
		rto:            ssmDefaultRTO,
		resendInterval: ssmResendInterval,
		resendMax:      ssmResendMaxAttempts,
	}
	dc.write = func(b []byte) error { return dc.ws.WriteMessage(websocket.BinaryMessage, b) }
	return dc
}

// dataChannelRWC adapts the SSM data channel to an io.ReadWriteCloser so an smux
// client session can run over it. The agent serves the port-forwarding data
// plane as an smux stream multiplexer, so reads return agent output payloads and
// writes are sent as input_stream_data.
type dataChannelRWC struct{ dc *ssmDataChannel }

func (c *dataChannelRWC) Read(p []byte) (int, error) { return c.dc.pr.Read(p) }

func (c *dataChannelRWC) Write(p []byte) (int, error) {
	if err := c.dc.sendData(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *dataChannelRWC) Close() error { return c.dc.close() }

type openDataChannelInput struct {
	MessageSchemaVersion string `json:"MessageSchemaVersion"`
	RequestId            string `json:"RequestId"`
	TokenValue           string `json:"TokenValue"`
	ClientId             string `json:"ClientId"`
	ClientVersion        string `json:"ClientVersion"`
}

func (dc *ssmDataChannel) open() error {
	input := openDataChannelInput{
		MessageSchemaVersion: "1.0",
		RequestId:            uuidString(newUUID()),
		TokenValue:           dc.token,
		ClientId:             uuidString(newUUID()),
		ClientVersion:        "1.2.0.0",
	}
	b, err := json.Marshal(input)
	if err != nil {
		return err
	}
	dc.writeMu.Lock()
	defer dc.writeMu.Unlock()
	return dc.ws.WriteMessage(websocket.TextMessage, b)
}

// start launches the read loop and blocks until the SSM handshake completes,
// the channel dies, or the handshake times out. After it returns, the read loop
// keeps running and feeds smux frames to the shared session.
func (dc *ssmDataChannel) start() error {
	go dc.readLoop()
	go dc.resendLoop()
	select {
	case <-dc.handshakeDone:
		return nil
	case <-dc.dead:
		if dc.deadErr != nil {
			return dc.deadErr
		}
		return fmt.Errorf("data channel closed before handshake")
	case <-time.After(30 * time.Second):
		return fmt.Errorf("handshake timed out")
	}
}

// close shuts the data channel down, unblocking both the smux reader and the
// read loop.
func (dc *ssmDataChannel) close() error {
	dc.closeOnce.Do(func() {
		if dc.stop != nil {
			close(dc.stop)
		}
		_ = dc.pw.Close()
		if dc.ws != nil {
			_ = dc.ws.Close()
		}
	})
	return nil
}

func (dc *ssmDataChannel) readLoop() {
	var exitErr error
	defer func() {
		dc.deadErr = exitErr
		_ = dc.pw.CloseWithError(exitErr) // unblock the smux reader
		close(dc.dead)
	}()

	for {
		_, data, err := dc.ws.ReadMessage()
		if err != nil {
			exitErr = err
			return
		}
		msg, err := deserializeAgentMessage(data)
		if err != nil {
			log.Printf("[WARN] ssm tunnel: dropping malformed message: %v", err)
			continue
		}
		if err := dc.handleMessage(msg); err != nil {
			exitErr = err
			return
		}
	}
}

// handleMessage processes one agent message. A non-nil error ends the channel.
func (dc *ssmDataChannel) handleMessage(msg *agentMessage) error {
	switch msg.MessageType {
	case smOutputStreamData:
		switch {
		case msg.SequenceNumber == dc.expectedSeq:
			dc.sendAcknowledge(msg)
			if err := dc.processOutput(msg); err != nil {
				return err
			}
			dc.expectedSeq++
			// Drain messages that were waiting for this one.
			for next, ok := dc.incoming[dc.expectedSeq]; ok; next, ok = dc.incoming[dc.expectedSeq] {
				delete(dc.incoming, dc.expectedSeq)
				if err := dc.processOutput(next); err != nil {
					return err
				}
				dc.expectedSeq++
			}
		case msg.SequenceNumber > dc.expectedSeq:
			// Ahead of a gap: buffer and acknowledge it. When the buffer is full,
			// leave it unacknowledged so the agent resends it later.
			if _, ok := dc.incoming[msg.SequenceNumber]; ok || len(dc.incoming) < dc.incomingCap {
				dc.incoming[msg.SequenceNumber] = msg
				dc.sendAcknowledge(msg)
			}
		default:
			// A retransmit of a processed message: our acknowledgement was lost or
			// late, so acknowledge it again and drop it.
			dc.sendAcknowledge(msg)
		}
	case smAcknowledge:
		var ack acknowledgeContent
		if err := json.Unmarshal(msg.Payload, &ack); err != nil {
			log.Printf("[WARN] ssm tunnel: parsing ack: %v", err)
			return nil
		}
		dc.processAck(ack.AcknowledgedMessageSequenceNumber)
	case smChannelClosed:
		log.Printf("[INFO] ssm tunnel: channel closed by agent")
		return io.EOF
	case smStartPublication, smPausePublication:
		// Ignored, as by the session-manager-plugin.
	}
	return nil
}

// processOutput handles one in-order output_stream_data message.
func (dc *ssmDataChannel) processOutput(msg *agentMessage) error {
	switch msg.PayloadType {
	case smPayloadTypeHandshakeRequest:
		dc.sendHandshakeResponse(msg.Payload)
	case smPayloadTypeHandshakeComplete:
		dc.handshakeOnce.Do(func() { close(dc.handshakeDone) })
	case smPayloadTypeOutput:
		if _, err := dc.pw.Write(msg.Payload); err != nil {
			return err
		}
	case smPayloadTypeError:
		log.Printf("[ERROR] ssm tunnel: agent reported error: %s", string(msg.Payload))
	}
	return nil
}

// processAck drops an acknowledged message from the resend buffer and updates
// the retransmission timeout from its round trip.
func (dc *ssmDataChannel) processAck(seq int64) {
	dc.outMu.Lock()
	defer dc.outMu.Unlock()
	for e := dc.outgoing.Front(); e != nil; e = e.Next() {
		pm := e.Value.(*pendingMessage)
		if pm.seq == seq {
			dc.updateRTOLocked(time.Since(pm.sentAt))
			dc.outgoing.Remove(e)
			return
		}
	}
}

// updateRTOLocked applies the session-manager-plugin's RTT smoothing. The
// caller holds outMu.
func (dc *ssmDataChannel) updateRTOLocked(sample time.Duration) {
	r := float64(sample)
	dc.rttVar = (1-ssmRTTVGain)*dc.rttVar + ssmRTTVGain*math.Abs(dc.rtt-r)
	dc.rtt = (1-ssmRTTGain)*dc.rtt + ssmRTTGain*r
	dc.rto = time.Duration(dc.rtt + math.Max(float64(ssmClockGranularity), 4*dc.rttVar))
	if dc.rto > ssmMaxRTO {
		dc.rto = ssmMaxRTO
	}
}

// resendLoop resends the oldest unacknowledged message once its timeout
// passes, and fails the channel when it stays unacknowledged too long.
func (dc *ssmDataChannel) resendLoop() {
	ticker := time.NewTicker(dc.resendInterval)
	defer ticker.Stop()
	for {
		select {
		case <-dc.stop:
			return
		case <-dc.dead:
			return
		case <-ticker.C:
		}
		if err := dc.resendDue(); err != nil {
			log.Printf("[WARN] ssm tunnel: %v; closing the session", err)
			_ = dc.close()
			return
		}
	}
}

func (dc *ssmDataChannel) resendDue() error {
	dc.outMu.Lock()
	e := dc.outgoing.Front()
	if e == nil {
		dc.outMu.Unlock()
		return nil
	}
	pm := e.Value.(*pendingMessage)
	if time.Since(pm.sentAt) <= dc.rto {
		dc.outMu.Unlock()
		return nil
	}
	if pm.attempts >= dc.resendMax {
		dc.outMu.Unlock()
		return fmt.Errorf("message %d unacknowledged after %d resends", pm.seq, pm.attempts)
	}
	pm.attempts++
	pm.sentAt = time.Now()
	raw := pm.raw
	dc.outMu.Unlock()

	dc.writeMu.Lock()
	defer dc.writeMu.Unlock()
	if err := dc.write(raw); err != nil {
		log.Printf("[DEBUG] ssm tunnel: resending message %d: %v", pm.seq, err)
	}
	return nil
}

// nextInput builds the next input_stream_data message on the shared client
// sequence, with the SYN flag on the first message (sequence 0). The handshake
// response and all subsequent smux data go through this one sequence: the agent
// advances its expected sequence as it processes the handshake response, so the
// smux frames that follow must be contiguous (sequence 1, 2, ...). Reusing
// sequence 0 makes the agent treat the first frame as a duplicate and drop it.
func (dc *ssmDataChannel) nextInput(payloadType uint32, p []byte) *agentMessage {
	flags := uint64(0)
	if dc.seq == 0 {
		flags = flagSyn
	}
	m := &agentMessage{
		MessageType:    smInputStreamData,
		SchemaVersion:  1,
		CreatedDate:    nowMillis(),
		SequenceNumber: dc.seq,
		Flags:          flags,
		MessageID:      newUUID(),
		PayloadType:    payloadType,
		Payload:        append([]byte(nil), p...),
	}
	dc.seq++
	return m
}

// sendInput serializes and sends one input_stream_data message under writeMu so
// the sequence counter and the websocket write stay consistent.
func (dc *ssmDataChannel) sendInput(payloadType uint32, p []byte) error {
	dc.writeMu.Lock()
	defer dc.writeMu.Unlock()
	m := dc.nextInput(payloadType, p)
	raw := m.serialize()
	// Track before writing so an ack that arrives at once finds the message.
	dc.outMu.Lock()
	if dc.outgoing.Len() >= dc.outgoingCap {
		dc.outgoing.Remove(dc.outgoing.Front())
	}
	dc.outgoing.PushBack(&pendingMessage{seq: m.SequenceNumber, raw: raw, sentAt: time.Now()})
	dc.outMu.Unlock()
	return dc.write(raw)
}

func (dc *ssmDataChannel) sendData(p []byte) error {
	return dc.sendInput(smPayloadTypeOutput, p)
}

type acknowledgeContent struct {
	AcknowledgedMessageType           string `json:"AcknowledgedMessageType"`
	AcknowledgedMessageId             string `json:"AcknowledgedMessageId"`
	AcknowledgedMessageSequenceNumber int64  `json:"AcknowledgedMessageSequenceNumber"`
	IsSequentialMessage               bool   `json:"IsSequentialMessage"`
}

func (dc *ssmDataChannel) sendAcknowledge(in *agentMessage) {
	content := acknowledgeContent{
		AcknowledgedMessageType:           in.MessageType,
		AcknowledgedMessageId:             uuidString(in.MessageID),
		AcknowledgedMessageSequenceNumber: in.SequenceNumber,
		IsSequentialMessage:               true,
	}
	b, err := json.Marshal(content)
	if err != nil {
		log.Printf("[WARN] ssm tunnel: marshaling ack: %v", err)
		return
	}
	m := &agentMessage{
		MessageType:    smAcknowledge,
		SchemaVersion:  1,
		CreatedDate:    nowMillis(),
		SequenceNumber: in.SequenceNumber,
		MessageID:      newUUID(),
		Payload:        b,
	}
	if err := dc.writeAgentMessage(m); err != nil {
		log.Printf("[WARN] ssm tunnel: sending ack: %v", err)
	}
}

type handshakeRequestPayload struct {
	AgentVersion           string `json:"AgentVersion"`
	RequestedClientActions []struct {
		ActionType       string          `json:"ActionType"`
		ActionParameters json.RawMessage `json:"ActionParameters"`
	} `json:"RequestedClientActions"`
}

type processedClientAction struct {
	ActionType   string `json:"ActionType"`
	ActionStatus int    `json:"ActionStatus"` // 1 = Success
	ActionResult any    `json:"ActionResult,omitempty"`
	Error        string `json:"Error,omitempty"`
}

type handshakeResponsePayload struct {
	ClientVersion          string                  `json:"ClientVersion"`
	ProcessedClientActions []processedClientAction `json:"ProcessedClientActions"`
	Errors                 []string                `json:"Errors"`
}

func (dc *ssmDataChannel) sendHandshakeResponse(reqPayload []byte) {
	var req handshakeRequestPayload
	if err := json.Unmarshal(reqPayload, &req); err != nil {
		log.Printf("[WARN] ssm tunnel: parsing handshake request: %v", err)
	}

	resp := handshakeResponsePayload{
		ClientVersion:          "1.2.0.0",
		ProcessedClientActions: []processedClientAction{},
		Errors:                 []string{},
	}
	for _, a := range req.RequestedClientActions {
		resp.ProcessedClientActions = append(resp.ProcessedClientActions, processedClientAction{
			ActionType:   a.ActionType,
			ActionStatus: 1, // Success
		})
	}

	b, err := json.Marshal(resp)
	if err != nil {
		log.Printf("[WARN] ssm tunnel: marshaling handshake response: %v", err)
		return
	}
	// The handshake response is the first client message: sequence 0 with the SYN
	// flag. It shares the data stream sequence so the smux frames that follow are
	// contiguous (sequence 1, 2, ...).
	if err := dc.sendInput(smPayloadTypeHandshakeResponse, b); err != nil {
		log.Printf("[WARN] ssm tunnel: sending handshake response: %v", err)
	}
}

func (dc *ssmDataChannel) writeAgentMessage(m *agentMessage) error {
	dc.writeMu.Lock()
	defer dc.writeMu.Unlock()
	return dc.write(m.serialize())
}

// ---- small helpers -------------------------------------------------------

func nowMillis() uint64 {
	return uint64(time.Now().UnixMilli())
}

func newUUID() [16]byte {
	var u [16]byte
	_, _ = rand.Read(u[:])
	u[6] = (u[6] & 0x0f) | 0x40 // version 4
	u[8] = (u[8] & 0x3f) | 0x80 // variant 10
	return u
}

func uuidString(u [16]byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}
