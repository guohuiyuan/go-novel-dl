// SPDX-License-Identifier: Unlicense OR MIT

package main

import (
	"strings"
	"testing"
)

func TestIOSBundleMetadata(t *testing.T) {
	bi := &buildInfo{
		name: "NovelDL", appID: "com.guohuiyuan.noveldl", target: "ios", minsdk: 13,
		version: Semver{Major: 1, Minor: 0, Patch: 24, VersionCode: 289},
	}
	for _, sdk := range []string{"18.5", "26.1"} {
		plist := strings.Join(strings.Fields(buildInfoPlist(bi, sdk)), "")
		for key, value := range map[string]string{
			"CFBundleShortVersionString": "<string>1.0.24</string>",
			"CFBundleVersion":            "<string>289</string>",
			"DTPlatformVersion":          "<string>" + sdk + "</string>",
			"DTSDKName":                  "<string>iphoneos" + sdk + "</string>",
			"MinimumOSVersion":           "<string>13.0</string>",
			"UILaunchScreen":             "<dict/>",
		} {
			if !strings.Contains(plist, "<key>"+key+"</key>"+value) {
				t.Errorf("SDK %s: expected %s to be %s", sdk, key, value)
			}
		}
		if strings.Contains(plist, "UILaunchStoryboardName") {
			t.Error("NovelDL does not bundle a launch storyboard")
		}
	}
}
