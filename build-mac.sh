#!/bin/sh
# Builds Ferest.app (Apple Silicon + Intel) and Ferest-Mac.dmg in dist/.
set -e
cd "$(dirname "$0")"
VERSION="${VERSION:-0.0.0}" # 0.0.0 is a development build that never updates itself
rm -rf dist
APP=dist/Ferest.app
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources" dist/tmp/icon.iconset

export MACOSX_DEPLOYMENT_TARGET=13.0
for arch in arm64 amd64; do
  CGO_ENABLED=1 GOOS=darwin GOARCH=$arch go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o dist/tmp/$arch .
done
lipo -create -output "$APP/Contents/MacOS/Ferest" dist/tmp/arm64 dist/tmp/amd64

for s in 16 32 128 256 512; do
  sips -z $s $s assets/icon.png --out dist/tmp/icon.iconset/icon_${s}x${s}.png >/dev/null
  sips -z $((s*2)) $((s*2)) assets/icon.png --out dist/tmp/icon.iconset/icon_${s}x${s}@2x.png >/dev/null
done
iconutil -c icns dist/tmp/icon.iconset -o "$APP/Contents/Resources/Ferest.icns"

cat > "$APP/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleName</key><string>Ferest</string>
  <key>CFBundleDisplayName</key><string>Ferest</string>
  <key>CFBundleIdentifier</key><string>io.github.zellias.ferest</string>
  <key>CFBundleExecutable</key><string>Ferest</string>
  <key>CFBundleIconFile</key><string>Ferest</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>$VERSION</string>
  <key>CFBundleVersion</key><string>$VERSION</string>
  <key>LSMinimumSystemVersion</key><string>13.0</string>
  <key>NSHighResolutionCapable</key><true/>
  <key>CFBundleDocumentTypes</key><array><dict>
    <key>CFBundleTypeRole</key><string>Viewer</string>
    <key>LSHandlerRank</key><string>None</string>
    <key>LSItemContentTypes</key><array><string>public.data</string><string>public.folder</string></array>
  </dict></array>
  <key>NSServices</key><array><dict>
    <key>NSMenuItem</key><dict><key>default</key><string>ارسال با فرست</string></dict>
    <key>NSMessage</key><string>sendFiles</string>
    <key>NSPortName</key><string>Ferest</string>
    <key>NSSendFileTypes</key><array><string>public.item</string></array>
    <key>NSRequiredContext</key><dict/>
  </dict></array>
  <key>NSLocalNetworkUsageDescription</key><string>Ferest looks for computers on your network and sends files to them.</string>
  <key>NSAppTransportSecurity</key><dict><key>NSAllowsLocalNetworking</key><true/></dict>
</dict></plist>
PLIST
codesign --force --sign - "$APP"

mkdir dist/tmp/dmg
cp -R "$APP" dist/tmp/dmg/
ln -s /Applications dist/tmp/dmg/Applications
hdiutil create -quiet -volname Ferest -srcfolder dist/tmp/dmg -ov -format UDZO dist/Ferest-Mac.dmg
rm -rf dist/tmp
