// SPDX-License-Identifier: MIT
package geyserlite

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
)

// build/agent-config/jni-config.json is a frozen GraalVM tracing-agent capture
// of the JNI entry points NetherNet's libdatachannel resolves by name, so it
// goes stale exactly when a pinned Geyser bump moves libdatachannel-java and
// the native library starts calling a callback method the image was never told
// about. native-image still builds (unregistered JNI methods are not a build
// error), and the shipped binary then dies at the first WebRTC event with
// java.lang.NoSuchMethodError.
//
// Measured on the Geyser 26.70+26.71 pin (6dfdca1, run 49980433333):
// libdatachannel-java moved 0.24.6.0-20261201.112142-16 -> 0.24.6.0-20261211.180842-17,
// which adds `@JNIAccess void PeerConnectionListener.onSelectedCandidatePairChange(String local, String remote)`
// (opencollab-incubator/libdatachannel-java commit 69b28db, "Expose changes of
// the selected candidate pair"). All three platform builds succeeded and every
// smoke lane died on the WebRTC join with
// `java.lang.NoSuchMethodError: tel.schich.libdatachannel.PeerConnectionListener.onSelectedCandidatePairChange(Ljava/lang/String;Ljava/lang/String;)V`,
// skipping publish-manifest and the four runtime integration gates.
//
// The capture cannot be regenerated in CI (it needs a live Bedrock client), so
// the libdatachannel block is pinned here to the callback surface declared by
// the pinned libdatachannel-java version. When a Geyser bump moves that
// dependency, this test fails first, in lint-test, instead of three ~15 minute
// native smoke jobs later.
const (
	jniConfigPath = "../build/agent-config/jni-config.json"

	// libdatachannelVersion is the dev.opencollab:libdatachannel-java-arch-detect
	// version pinned by Geyser 6dfdca1 (gradle/libs.versions.toml).
	libdatachannelVersion = "0.24.6.0-20261211.180842-17"
)

// libdatachannelJNISurface is every JNI-accessed class/method pair the pinned
// libdatachannel-java version looks up in the image. Keys are class names,
// values are `name(parameterTypes...)` strings.
var libdatachannelJNISurface = map[string][]string{
	"tel.schich.libdatachannel.CandidatePair": {
		"parse(java.lang.String,java.lang.String)",
	},
	"tel.schich.libdatachannel.DataChannelReliability": {
		"<init>(boolean,boolean,long,int)",
	},
	"tel.schich.libdatachannel.IceUdpMuxListener": {
		"dispatch(long,java.lang.String,java.lang.String,java.lang.String,int)",
	},
	"tel.schich.libdatachannel.LibDataChannel": {
		"freeOnGarbageCollection(java.lang.Object,long)",
		"initialNativeLogLevel()",
		"log(int,java.lang.String)",
	},
	"tel.schich.libdatachannel.PeerConnection": {
		"nativeCloseCompleted()",
	},
	"tel.schich.libdatachannel.PeerConnectionListener": {
		"onChannelAvailable(int)",
		"onChannelBinaryMessage(int,java.nio.ByteBuffer)",
		"onChannelBufferedAmountLow(int)",
		"onChannelClosed(int)",
		"onChannelError(int,java.lang.String)",
		"onChannelOpen(int)",
		"onChannelTextMessage(int,java.lang.String)",
		"onDataChannel(int)",
		"onGatheringStateChange(int)",
		"onIceStateChange(int)",
		"onLocalCandidate(java.lang.String,java.lang.String)",
		"onLocalDescription(java.lang.String,java.lang.String)",
		"onSelectedCandidatePairChange(java.lang.String,java.lang.String)",
		"onSignalingStateChange(int)",
		"onStateChange(int)",
		"onTrack(int)",
	},
	"tel.schich.libdatachannel.SctpStats": {
		"create(int,int,long,long,long,long,long,long,long,long,long,long,long,long)",
	},
	"tel.schich.libdatachannel.StunBinding": {
		"create(java.lang.String,int,java.lang.String,int,int,long,long,long,long,long)",
	},
	"tel.schich.libdatachannel.exception.FailureException": {
		"<init>(java.lang.String)",
	},
	"tel.schich.libdatachannel.exception.InvalidException": {
		"<init>(java.lang.String)",
	},
	"tel.schich.libdatachannel.exception.NativeOperationException": {
		"<init>(java.lang.String,int,java.lang.String)",
	},
	"tel.schich.libdatachannel.exception.NotAvailableException": {
		"<init>(java.lang.String)",
	},
	"tel.schich.libdatachannel.exception.TooSmallException": {
		"<init>(java.lang.String)",
	},
	"tel.schich.libdatachannel.exception.UnknownFailureException": {
		"<init>(int,java.lang.String)",
	},
}

type jniConfigEntry struct {
	Name    string `json:"name"`
	Methods []struct {
		Name           string   `json:"name"`
		ParameterTypes []string `json:"parameterTypes"`
	} `json:"methods"`
}

func TestJNIConfigPinsLibdatachannelCallbackSurface(t *testing.T) {
	raw, err := os.ReadFile(jniConfigPath)
	if err != nil {
		t.Fatalf("read %s: %v", jniConfigPath, err)
	}
	var entries []jniConfigEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("parse %s: %v", jniConfigPath, err)
	}

	got := map[string][]string{}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name, "tel.schich.libdatachannel.") {
			continue
		}
		sigs := make([]string, 0, len(e.Methods))
		for _, m := range e.Methods {
			sigs = append(sigs, fmt.Sprintf("%s(%s)", m.Name, strings.Join(m.ParameterTypes, ",")))
		}
		sort.Strings(sigs)
		got[e.Name] = sigs
	}

	for class, want := range libdatachannelJNISurface {
		wantSorted := append([]string(nil), want...)
		sort.Strings(wantSorted)
		gotSorted := got[class]
		if strings.Join(gotSorted, "\n") != strings.Join(wantSorted, "\n") {
			t.Errorf("%s JNI surface for libdatachannel-java %s:\n got: %v\nwant: %v",
				class, libdatachannelVersion, gotSorted, wantSorted)
		}
	}
	for class := range got {
		if _, ok := libdatachannelJNISurface[class]; !ok {
			t.Errorf("jni-config registers %s, which is not part of the pinned libdatachannel-java %s surface; update the contract together with the pin",
				class, libdatachannelVersion)
		}
	}
}

func TestJNIConfigRegistersSelectedCandidatePairCallback(t *testing.T) {
	raw, err := os.ReadFile(jniConfigPath)
	if err != nil {
		t.Fatalf("read %s: %v", jniConfigPath, err)
	}
	var entries []jniConfigEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("parse %s: %v", jniConfigPath, err)
	}
	want := "onSelectedCandidatePairChange(java.lang.String,java.lang.String)"
	for _, e := range entries {
		if e.Name != "tel.schich.libdatachannel.PeerConnectionListener" {
			continue
		}
		for _, m := range e.Methods {
			if fmt.Sprintf("%s(%s)", m.Name, strings.Join(m.ParameterTypes, ",")) == want {
				return
			}
		}
		t.Fatalf("PeerConnectionListener is registered but lacks %s; libdatachannel-java %s calls it over JNI and the native smoke join fails with NoSuchMethodError without it", want, libdatachannelVersion)
	}
	t.Fatal("jni-config.json has no tel.schich.libdatachannel.PeerConnectionListener entry")
}
