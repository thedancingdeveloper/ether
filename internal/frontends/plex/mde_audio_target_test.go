package plex

import (
	"net/url"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// rokuMDEExtra is Plex for Roku's profile extra on an MDE decision. A Roku
// whose display or receiver decodes Dolby audio appends ac3/eac3 transcode
// targets; one that does not appends none.
func rokuMDEExtra(dolby bool) string {
	extra := "append-transcode-target-codec(type=videoProfile&context=streaming&protocol=http&videoCodec=hevc)" +
		"+add-limitation(scope=videoCodec&scopeName=hevc&type=upperBound&name=video.bitDepth&value=10&isRequired=false)" +
		"+add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.level&value=41)" +
		"+add-limitation(scope=videoAudioCodec&scopeName=mp3&type=upperBound&name=audio.channels&replace=true&value=0)"
	if dolby {
		extra += "+append-transcode-target-audio-codec(type=videoProfile&context=streaming&protocol=http&audioCodec=ac3)" +
			"+add-limitation(scope=videoAudioCodec&scopeName=ac3&type=upperBound&name=audio.channels&value=6&isRequired=false)" +
			"+append-transcode-target-audio-codec(type=videoProfile&context=streaming&protocol=http&audioCodec=eac3)" +
			"+add-limitation(scope=videoAudioCodec&scopeName=eac3&type=upperBound&name=audio.channels&value=8&isRequired=false)"
	}
	return extra
}

// rokuMDEStart runs a Roku MDE decision and its start.mkv, and returns the
// decision the encoder session started with.
func rokuMDEStart(t *testing.T, audioCodec string, dolby bool) core.Decision {
	t.Helper()
	f := newFixture()
	f.srv.setTranscoder(&realDecider{f.trans})
	t.Cleanup(func() { _ = f.srv.Close() })
	channels, layout := 6, "5.1(side)"
	if audioCodec == "mp3" {
		channels, layout = 2, "stereo"
	}
	f.playback.info = core.MediaInfo{Container: "mkv", Duration: sampleInfo.Duration, Size: sampleInfo.Size, BitrateKbps: 24000, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Profile: "High", BitDepth: 8, Width: 1920, Height: 1080, FrameRate: 23.976, BitrateKbps: 22000},
		{Index: 1, Type: "audio", Codec: audioCodec, Language: "eng", Channels: channels, ChannelLayout: layout, SampleRate: 48000, Default: true},
	}}
	hdr := []string{
		"X-Plex-Product", "Plex for Roku", "X-Plex-Platform", "Roku", "X-Plex-Device", "Roku Express 4K+",
		"X-Plex-Model", "3940X2", "X-Plex-Version", "9.22.12.12224-75ec5824f",
		"X-Plex-Client-Identifier", "roku-mde-audio", "X-Plex-Session-Identifier", "roku-mde-audio-playback",
	}
	common := "path=/library/metadata/" + fightClub.Key.String() +
		"&mediaIndex=0&partIndex=0&protocol=http&directPlay=0&directStream=1&videoQuality=100&videoResolution=1920x1080" +
		"&session=roku-mde-audio-1&X-Plex-Client-Profile-Extra=" + url.QueryEscape(rokuMDEExtra(dolby))
	if rec := f.get(t, "/video/:/transcode/universal/decision?"+common+"&hasMDE=1", append(jsonAccept, hdr...)...); rec.Code != 200 {
		t.Fatalf("decision: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.get(t, "/video/:/transcode/universal/start.mkv?"+common, hdr...); rec.Code != 200 {
		t.Fatalf("start.mkv: %d %s", rec.Code, rec.Body.String())
	}
	f.trans.mu.Lock()
	h := f.trans.sessions["roku-mde-audio-1"]
	f.trans.mu.Unlock()
	if h == nil {
		t.Fatalf("start.mkv started no encoder session")
	}
	return h.req.Decision
}

// A Roku that declares no Dolby audio target must get stereo AAC. Copying
// E-AC-3/AC-3 to it, or encoding DTS to E-AC-3, plays silent.
func TestRokuMDEWithoutDolbyTargetGetsStereoAAC(t *testing.T) {
	for _, src := range []string{"dts", "eac3", "ac3", "mp3"} {
		d := rokuMDEStart(t, src, false)
		if d.AudioCopy || d.AudioCodec != "aac" || d.AudioChannels > 2 || !strings.Contains(d.Reason, "-> aac 2ch") {
			t.Errorf("%s source: audio copy=%v codec=%q channels=%d (reason %q), want aac at most 2 channels", src, d.AudioCopy, d.AudioCodec, d.AudioChannels, d.Reason)
		}
	}
}

// A Roku that declares ac3/eac3 targets keeps surround: E-AC-3 is copied and
// DTS is encoded to E-AC-3.
func TestRokuMDEWithDolbyTargetKeepsSurround(t *testing.T) {
	if d := rokuMDEStart(t, "eac3", true); !d.AudioCopy {
		t.Errorf("eac3 source: audio copy=%v codec=%q (reason %q), want eac3 copied", d.AudioCopy, d.AudioCodec, d.Reason)
	}
	if d := rokuMDEStart(t, "dts", true); d.AudioCopy || d.AudioCodec != "eac3" {
		t.Errorf("dts source: audio copy=%v codec=%q (reason %q), want encoded to eac3", d.AudioCopy, d.AudioCodec, d.Reason)
	}
}

func TestAndroidMDEKeepsRegistryAudioCapabilities(t *testing.T) {
	pr := &Request{Platform: "Android", Product: "Plex for Android (TV)", Device: "SHIELD Android TV"}
	p := &playRequest{mde: true, protocol: core.ProtocolHLS}
	p.caps.AudioCodecs = []string{"aac", "ac3"}
	ps := &core.PlaySession{Info: core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}}
	if err := (&Server{}).applyDeviceProfile(pr, nil, ps, p); err != nil {
		t.Fatal(err)
	}
	if !p.caps.SupportsAudio("ac3") || len(p.caps.TranscodeAudioCodecs) != 0 {
		t.Fatalf("Android MDE audio unexpectedly narrowed: %+v", p.caps)
	}
}
