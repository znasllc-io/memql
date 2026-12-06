package calls

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"math"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/webrtc/v4"
	callrules "github.com/znasllc-io/memql/component/calls"
	transport "github.com/znasllc-io/memql/component/server"
	"golang.org/x/image/draw"
	"golang.org/x/image/vp8"
)

const cameraCaptureDeadline = 8 * time.Second

func (s *Service) cameraCaptureBinding(ctx context.Context, room roomRow, binding mediaSignalBinding) error {
	if binding.ViewingID == "" || binding.Kind != string(callrules.KindSampler) {
		return accountRefusal("media_admission_invalid")
	}
	viewing, err := s.store.cameraViewing(ctx, room.OwnerUserID, room.AccountID, room.SiteID, room.ID)
	if err != nil || viewing == nil || viewing.ID != binding.ViewingID || viewing.State.GrantID != binding.GrantID || viewing.State.ApprovalDigest != binding.ApprovalDigest || viewing.State.Held || viewing.State.State == "held" || viewing.State.State == "closed" {
		return accountRefusal("media_admission_closed")
	}
	seat, err := s.store.seatByID(ctx, room.OwnerUserID, room.AccountID, viewing.State.AgentSeatID)
	if err != nil || seat == nil || !seat.occupying() || seat.RoomID != room.ID {
		return accountRefusal("media_admission_closed")
	}
	grant, err := s.store.delegation(ctx, room.OwnerUserID, room.AccountID, binding.GrantID)
	if err != nil || grant == nil || grant.KeyID != room.KeyID || !grant.State.RevokedAt.IsZero() || !s.now().Before(grant.State.Request.ExpiresAt) || delegationApprovalDigest(grant) != binding.ApprovalDigest {
		return accountRefusal("delegation_inactive")
	}
	return nil
}

func (s *Service) cameraCaptureCurrent(ctx context.Context, room roomRow, identity string) (bool, error) {
	journal, err := s.store.mediaSignals(ctx, room)
	if err != nil || journal == nil {
		return false, err
	}
	for _, intent := range journal.Intents {
		if intent.Binding.Identity == identity && intent.Binding.ViewingID != "" && (intent.State == "pending" || intent.State == "active") && s.now().Before(intent.ExpiresAt) {
			return s.checkMediaBinding(ctx, room, intent.Binding) == nil, nil
		}
	}
	return false, nil
}

func cameraVP8Descriptor(payload []byte) (offset int, start bool, ok bool) {
	if len(payload) < 1 {
		return 0, false, false
	}
	extended, begins, partition := payload[0]&0x80 != 0, payload[0]&0x10 != 0, payload[0]&0x07
	offset = 1
	if extended {
		if len(payload) < 2 {
			return 0, false, false
		}
		flags := payload[1]
		offset = 2
		if flags&0x80 != 0 {
			if len(payload) <= offset {
				return 0, false, false
			}
			if payload[offset]&0x80 != 0 {
				offset++
			}
			offset++
		}
		if flags&0x40 != 0 {
			offset++
		}
		if flags&0x30 != 0 {
			offset++
		}
	}
	return offset, begins && partition == 0, len(payload) > offset
}

func cameraDecodeVP8(frame []byte) (image.Image, error) {
	decoder := vp8.NewDecoder()
	decoder.Init(bytes.NewReader(frame), len(frame))
	header, err := decoder.DecodeFrameHeader()
	if err != nil || !header.KeyFrame {
		return nil, errors.New("not a VP8 key frame")
	}
	return decoder.DecodeFrame()
}

func cameraJPEG(source image.Image, full bool) ([]byte, error) {
	bounds := source.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width < 1 || height < 1 || width > 1280 || height > 720 {
		return nil, errors.New("camera frame exceeds the source bounds")
	}
	if !full && max(width, height) > 640 {
		scale := float64(640) / float64(max(width, height))
		target := image.NewRGBA(image.Rect(0, 0, max(1, int(math.Round(float64(width)*scale))), max(1, int(math.Round(float64(height)*scale)))))
		draw.ApproxBiLinear.Scale(target, target.Bounds(), source, bounds, draw.Src, nil)
		source = target
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, source, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	if out.Len() == 0 || out.Len() > 512<<10 {
		return nil, errors.New("camera JPEG exceeds its byte bound")
	}
	return out.Bytes(), nil
}

// captureApprovedCamera takes one still through the engine's own signal guard.
// The loopback listener is local to this request and exposes no external route.
func (s *Service) captureApprovedCamera(ctx context.Context, room roomRow, lease resourceLease, full bool) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, cameraCaptureDeadline)
	defer cancel()
	viewing, err := s.store.cameraViewing(ctx, room.OwnerUserID, room.AccountID, room.SiteID, room.ID)
	if err != nil || viewing == nil {
		return nil, errors.New("no open viewing")
	}
	grantID := viewing.State.GrantID
	identity, err := callrules.NewToken(s.random, identityBytes)
	if err != nil {
		return nil, err
	}
	identity = "still-" + identity
	pepper, err := s.pepperOr(ctx, callrules.ErrForbidden)
	if err != nil {
		return nil, err
	}
	proof, err := signMediaBinding(mediaSignalBinding{Version: 1, RoomID: room.ID, Identity: identity, Kind: string(callrules.KindSampler), ViewingID: viewing.ID, GrantID: grantID, ApprovalDigest: viewing.State.ApprovalDigest}, pepper)
	if err != nil {
		return nil, err
	}
	server, err := s.store.MediaServerByID(ctx, room.MediaServerID)
	if err != nil || server == nil {
		return nil, errors.New("media server is unavailable")
	}
	credential, err := s.credential(ctx, *server)
	if err != nil {
		return nil, err
	}
	grant, _ := callrules.GrantFor(callrules.KindSampler)
	pass, err := mintPassWithSpec(credential.Key, credential.Secret, callrules.KindSampler, room.MediaRoom, identity, "", map[string]string{mediaAdmissionAttribute: proof}, cameraCaptureDeadline, grant)
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	httpServer := &http.Server{Handler: transport.NewMediaSignalHandler(s)}
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(listener) }()
	defer func() {
		_ = httpServer.Close()
		select {
		case <-served:
		case <-time.After(time.Second):
			s.logger.Warn("calls: the local camera-capture signal listener did not stop")
		}
	}()
	subscribed := make(chan *webrtc.TrackRemote, 1)
	callback := lksdk.NewRoomCallback()
	callback.OnTrackSubscribed = func(track *webrtc.TrackRemote, _ *lksdk.RemoteTrackPublication, _ *lksdk.RemoteParticipant) {
		if track.Kind() == webrtc.RTPCodecTypeVideo {
			select {
			case subscribed <- track:
			default:
			}
		}
	}
	hidden, err := lksdk.ConnectToRoomWithToken("http://"+listener.Addr().String(), pass, callback, lksdk.WithAutoSubscribe(false), lksdk.WithConnectTimeout(cameraCaptureDeadline))
	if err != nil {
		return nil, err
	}
	defer hidden.Disconnect()
	var camera *lksdk.RemoteTrackPublication
	for camera == nil {
		if participant := hidden.GetParticipantByIdentity(lease.Identity); participant != nil {
			for _, publication := range participant.TrackPublications() {
				if remote, ok := publication.(*lksdk.RemoteTrackPublication); ok && publication.Kind() == lksdk.TrackKindVideo && publication.Source() == livekit.TrackSource_CAMERA {
					camera = remote
				}
			}
		}
		if camera != nil {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := camera.SetSubscribed(true); err != nil {
		return nil, err
	}
	var track *webrtc.TrackRemote
	select {
	case track = <-subscribed:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if track.Kind() != webrtc.RTPCodecTypeVideo || !strings.EqualFold(track.Codec().MimeType, webrtc.MimeTypeVP8) {
		return nil, errors.New("the camera track is not VP8 video")
	}
	var frame []byte
	var timestamp uint32
	started := false
	for {
		if err := track.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			return nil, err
		}
		packet, _, err := track.ReadRTP()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		if packet.Timestamp != timestamp {
			frame, started = nil, false
		}
		offset, start, ok := cameraVP8Descriptor(packet.Payload)
		if !ok {
			frame, started = nil, false
			continue
		}
		if start {
			frame, timestamp, started = nil, packet.Timestamp, true
		}
		if !started {
			continue
		}
		frame = append(frame, packet.Payload[offset:]...)
		if !packet.Marker || len(frame) < 3 || frame[0]&1 != 0 {
			continue
		}
		picture, decodeErr := cameraDecodeVP8(frame)
		if decodeErr != nil {
			frame, started = nil, false
			continue
		}
		return cameraJPEG(picture, full)
	}
}
