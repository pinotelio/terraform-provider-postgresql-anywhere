package postgresql

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
)

// TestSSMDataSequencing locks in the data-channel sequencing: the port-forwarding
// data stream starts at sequence 0 with the SYN flag and increments from there.
// The handshake response is sent outside this sequence (the agent does not count
// it toward the expected data sequence), so the first data message must be 0 —
// starting at 1 makes the agent buffer the data as out-of-order until it times
// out.
func TestSSMInputSequencing(t *testing.T) {
	dc := &ssmDataChannel{}

	// The handshake response is the first client message: sequence 0 with SYN.
	hs := dc.nextInput(smPayloadTypeHandshakeResponse, []byte("handshake"))
	if hs.SequenceNumber != 0 || hs.Flags != flagSyn {
		t.Fatalf("handshake response: seq=%d flags=%d, want seq=0 flags=%d", hs.SequenceNumber, hs.Flags, flagSyn)
	}

	// smux data frames follow contiguously at sequence 1, 2, ... with no SYN.
	for i := int64(1); i <= 3; i++ {
		d := dc.nextInput(smPayloadTypeOutput, []byte("x"))
		if d.SequenceNumber != i {
			t.Fatalf("data message: sequence = %d, want %d", d.SequenceNumber, i)
		}
		if d.Flags != 0 {
			t.Fatalf("data message %d: flags = %d, want 0 (SYN only on the first)", i, d.Flags)
		}
	}
}

// testDataChannel returns a data channel whose frames are recorded instead of
// sent, plus a function returning the output bytes delivered so far.
func testDataChannel(t *testing.T) (*ssmDataChannel, *frameLog, func() string) {
	t.Helper()
	pr, pw := io.Pipe()
	dc := newSSMDataChannel(nil, "token", pr, pw)
	fl := &frameLog{}
	dc.write = fl.add

	var mu sync.Mutex
	var out bytes.Buffer
	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := pr.Read(buf)
			mu.Lock()
			out.Write(buf[:n])
			mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { _ = dc.close() })
	return dc, fl, func() string {
		mu.Lock()
		defer mu.Unlock()
		return out.String()
	}
}

type frameLog struct {
	mu     sync.Mutex
	frames []*agentMessage
}

func (f *frameLog) add(b []byte) error {
	m, err := deserializeAgentMessage(b)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.frames = append(f.frames, m)
	f.mu.Unlock()
	return nil
}

// acked returns the sequence numbers acknowledged so far.
func (f *frameLog) acked(t *testing.T) []int64 {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var seqs []int64
	for _, m := range f.frames {
		if m.MessageType != smAcknowledge {
			continue
		}
		var a acknowledgeContent
		if err := json.Unmarshal(m.Payload, &a); err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, a.AcknowledgedMessageSequenceNumber)
	}
	return seqs
}

// sent counts input_stream_data frames carrying the given sequence number.
func (f *frameLog) sent(seq int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, m := range f.frames {
		if m.MessageType == smInputStreamData && m.SequenceNumber == seq {
			n++
		}
	}
	return n
}

func outputMsg(seq int64, payload string) *agentMessage {
	return &agentMessage{
		MessageType:    smOutputStreamData,
		SequenceNumber: seq,
		MessageID:      newUUID(),
		PayloadType:    smPayloadTypeOutput,
		Payload:        []byte(payload),
	}
}

func ackMsg(t *testing.T, seq int64) *agentMessage {
	t.Helper()
	b, err := json.Marshal(acknowledgeContent{AcknowledgedMessageType: smInputStreamData, AcknowledgedMessageSequenceNumber: seq})
	if err != nil {
		t.Fatal(err)
	}
	return &agentMessage{MessageType: smAcknowledge, MessageID: newUUID(), Payload: b}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// An acknowledged message is never resent by the agent, so one that arrives
// ahead of a gap must be kept and delivered once the gap fills.
func TestSSMDataChannelReordersInbound(t *testing.T) {
	dc, fl, out := testDataChannel(t)
	for _, m := range []*agentMessage{outputMsg(2, "c"), outputMsg(0, "a"), outputMsg(3, "d"), outputMsg(1, "b")} {
		if err := dc.handleMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "ordered output", func() bool { return out() == "abcd" })
	if dc.expectedSeq != 4 || len(dc.incoming) != 0 {
		t.Fatalf("expectedSeq=%d buffered=%d, want 4 and 0", dc.expectedSeq, len(dc.incoming))
	}
	if got := fl.acked(t); len(got) != 4 {
		t.Fatalf("acked %v, want all four", got)
	}
}

func TestSSMDataChannelDuplicateIsReacked(t *testing.T) {
	dc, fl, out := testDataChannel(t)
	for _, m := range []*agentMessage{outputMsg(0, "a"), outputMsg(0, "a")} {
		if err := dc.handleMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "output", func() bool { return out() == "a" })
	if got := fl.acked(t); len(got) != 2 {
		t.Fatalf("acked %v, want the retransmit acknowledged too", got)
	}
	if out() != "a" {
		t.Fatalf("output %q, want the duplicate dropped", out())
	}
}

// With the buffer full, a message ahead of the gap is left unacknowledged so
// the agent resends it rather than considering it delivered.
func TestSSMDataChannelFullBufferLeavesUnacked(t *testing.T) {
	dc, fl, _ := testDataChannel(t)
	dc.incomingCap = 1
	for _, m := range []*agentMessage{outputMsg(1, "b"), outputMsg(2, "c")} {
		if err := dc.handleMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	if got := fl.acked(t); len(got) != 1 || got[0] != 1 {
		t.Fatalf("acked %v, want only 1", got)
	}
}

func TestSSMDataChannelResendsUntilAcked(t *testing.T) {
	dc, fl, _ := testDataChannel(t)
	dc.rto = 10 * time.Millisecond
	dc.resendInterval = 5 * time.Millisecond
	go dc.resendLoop()

	if err := dc.sendData([]byte("query")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a resend", func() bool { return fl.sent(0) >= 2 })

	if err := dc.handleMessage(ackMsg(t, 0)); err != nil {
		t.Fatal(err)
	}
	dc.outMu.Lock()
	pending := dc.outgoing.Len()
	dc.outMu.Unlock()
	if pending != 0 {
		t.Fatalf("%d messages pending after ack, want 0", pending)
	}
	n := fl.sent(0)
	time.Sleep(50 * time.Millisecond)
	if fl.sent(0) != n {
		t.Fatal("message resent after it was acknowledged")
	}
}

func TestSSMDataChannelFailsAfterMaxResends(t *testing.T) {
	dc, _, _ := testDataChannel(t)
	dc.rto = time.Millisecond
	dc.resendInterval = time.Millisecond
	dc.resendMax = 3
	go dc.resendLoop()

	if err := dc.sendData([]byte("query")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-dc.stop:
	case <-time.After(2 * time.Second):
		t.Fatal("channel not closed after the resend limit")
	}
}

func TestSSMRetransmissionTimeout(t *testing.T) {
	dc, _, _ := testDataChannel(t)
	for i := 0; i < 50; i++ {
		dc.updateRTOLocked(40 * time.Millisecond)
	}
	if dc.rto < 40*time.Millisecond || dc.rto > 60*time.Millisecond {
		t.Fatalf("rto = %v after steady 40ms samples, want about 50ms", dc.rto)
	}
	dc.updateRTOLocked(30 * time.Second)
	if dc.rto != ssmMaxRTO {
		t.Fatalf("rto = %v, want capped at %v", dc.rto, ssmMaxRTO)
	}
}

func TestPickBastion(t *testing.T) {
	cases := []struct {
		ids     []string
		current string
		want    string
	}{
		{[]string{"i-a", "i-b"}, "i-b", "i-b"},
		{[]string{"i-a", "i-b"}, "i-gone", "i-a"},
		{[]string{"i-a"}, "", "i-a"},
	}
	for _, c := range cases {
		if got := pickBastion(c.ids, c.current); got != c.want {
			t.Errorf("pickBastion(%v, %q) = %q, want %q", c.ids, c.current, got, c.want)
		}
	}
}

type fakeEC2 struct{ ids []string }

func (f *fakeEC2) DescribeInstances(context.Context, *ec2.DescribeInstancesInput, ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	var insts []ec2types.Instance
	for _, id := range f.ids {
		insts = append(insts, ec2types.Instance{InstanceId: aws.String(id)})
	}
	return &ec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: insts}}}, nil
}

func TestDiscoverBastionIDs(t *testing.T) {
	ctx := context.Background()
	ids, err := discoverBastionIDs(ctx, &fakeEC2{ids: []string{"i-a", "i-b"}}, SSMTunnelConfig{InstanceName: "bastion"})
	if err != nil || len(ids) != 2 {
		t.Fatalf("ids=%v err=%v", ids, err)
	}
	if _, err := discoverBastionIDs(ctx, &fakeEC2{}, SSMTunnelConfig{InstanceName: "bastion"}); err == nil {
		t.Fatal("want an error when nothing matches")
	}
	if _, err := discoverBastionIDs(ctx, &fakeEC2{ids: []string{"i-a"}}, SSMTunnelConfig{}); err == nil {
		t.Fatal("want an error without discovery filters")
	}
}

type fakeECS struct{ tasks []ecstypes.Task }

func (f *fakeECS) ListTasks(context.Context, *ecs.ListTasksInput, ...func(*ecs.Options)) (*ecs.ListTasksOutput, error) {
	var arns []string
	for _, t := range f.tasks {
		arns = append(arns, aws.ToString(t.TaskArn))
	}
	return &ecs.ListTasksOutput{TaskArns: arns}, nil
}

func (f *fakeECS) DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error) {
	return &ecs.DescribeTasksOutput{Tasks: f.tasks}, nil
}

func ecsTask(id, status string, containers ...ecstypes.Container) ecstypes.Task {
	return ecstypes.Task{
		TaskArn:    aws.String("arn:aws:ecs:eu-west-1:111111111111:task/app/" + id),
		LastStatus: aws.String(status),
		Containers: containers,
	}
}

func ecsContainer(name, runtimeID, agentStatus string) ecstypes.Container {
	c := ecstypes.Container{Name: aws.String(name), LastStatus: aws.String("RUNNING"), RuntimeId: aws.String(runtimeID)}
	if agentStatus != "" {
		c.ManagedAgents = []ecstypes.ManagedAgent{{Name: ecstypes.ManagedAgentNameExecuteCommandAgent, LastStatus: aws.String(agentStatus)}}
	}
	return c
}

func TestDiscoverECSTargets(t *testing.T) {
	ctx := context.Background()
	cfg := SSMTunnelConfig{ECSCluster: "arn:aws:ecs:eu-west-1:111111111111:cluster/app", ECSService: "api"}
	f := &fakeECS{tasks: []ecstypes.Task{
		ecsTask("t1", "RUNNING", ecsContainer("sidecar", "t1-0", ""), ecsContainer("api", "t1-1", "RUNNING")),
		ecsTask("t2", "PROVISIONING", ecsContainer("api", "t2-1", "RUNNING")),
		ecsTask("t3", "RUNNING", ecsContainer("api", "t3-1", "PENDING")),
	}}

	got, err := discoverECSTargets(ctx, f, cfg)
	if err != nil || len(got) != 1 || got[0] != "ecs:app_t1_t1-1" {
		t.Fatalf("got %v, %v; want [ecs:app_t1_t1-1]", got, err)
	}

	cfg.ECSContainer = "sidecar"
	if _, err := discoverECSTargets(ctx, f, cfg); err == nil {
		t.Fatal("want an error when the named container has no ECS Exec agent")
	}
	if _, err := discoverECSTargets(ctx, &fakeECS{}, cfg); err == nil {
		t.Fatal("want an error when the service has no running task")
	}
}

func TestValidateTarget(t *testing.T) {
	cases := []struct {
		cfg     SSMTunnelConfig
		wantErr bool
	}{
		{SSMTunnelConfig{InstanceName: "bastion"}, false},
		{SSMTunnelConfig{ECSCluster: "app", ECSService: "api"}, false},
		{SSMTunnelConfig{ECSCluster: "app"}, true},
		{SSMTunnelConfig{ECSService: "api", ECSContainer: "api"}, true},
		{SSMTunnelConfig{InstanceID: "i-a", ECSCluster: "app", ECSService: "api"}, true},
	}
	for _, c := range cases {
		if err := c.cfg.validateTarget(); (err != nil) != c.wantErr {
			t.Errorf("validateTarget(%+v) = %v, wantErr %v", c.cfg, err, c.wantErr)
		}
	}
}
