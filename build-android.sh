#!/bin/sh
# Builds dist/Ferest-Android.apk (arm64, Android 11+) with the plain SDK tools.
# Signing: set ANDROID_KEYSTORE and ANDROID_KEYSTORE_PASSWORD (key alias "ferest").
# Without them a throwaway test key is used; such a build cannot update a released one.
set -e
cd "$(dirname "$0")"
VERSION="${VERSION:-0.0.0}"
SDK="${ANDROID_HOME:-$HOME/Library/Android/sdk}"
TOOLS="$SDK/build-tools/$(ls "$SDK/build-tools" | sort -V | tail -1)"
JAR="$SDK/platforms/android-35/android.jar"
if [ -z "$JAVA_HOME" ] && [ -d "/Applications/Android Studio.app/Contents/jbr/Contents/Home" ]; then
  export JAVA_HOME="/Applications/Android Studio.app/Contents/jbr/Contents/Home"
fi
[ -n "$JAVA_HOME" ] && export PATH="$JAVA_HOME/bin:$PATH"

OUT=dist/android
rm -rf "$OUT" dist/Ferest-Android.apk
mkdir -p "$OUT/classes" "$OUT/lib/arm64-v8a"

CGO_ENABLED=0 GOOS=android GOARCH=arm64 go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o "$OUT/lib/arm64-v8a/libferest.so" .

IFS=. read -r major minor patch <<VER
$VERSION
VER
CODE=$((major * 10000 + minor * 100 + patch + 1))

"$TOOLS/aapt2" compile --dir android/res -o "$OUT/res.zip"
"$TOOLS/aapt2" link -I "$JAR" --manifest android/AndroidManifest.xml \
  --min-sdk-version 30 --target-sdk-version 35 --version-code "$CODE" --version-name "$VERSION" \
  -o "$OUT/base.apk" "$OUT/res.zip"
javac -nowarn --release 11 -classpath "$JAR" -d "$OUT/classes" android/src/io/github/zellias/ferest/*.java
"$TOOLS/d8" --min-api 30 --lib "$JAR" --output "$OUT" $(find "$OUT/classes" -name '*.class')
(cd "$OUT" && zip -q base.apk classes.dex lib/arm64-v8a/libferest.so)
"$TOOLS/zipalign" -f -p 4 "$OUT/base.apk" "$OUT/aligned.apk"

if [ -z "$ANDROID_KEYSTORE" ]; then
  ANDROID_KEYSTORE="$OUT/test.keystore"
  ANDROID_KEYSTORE_PASSWORD=testtest
  keytool -genkeypair -keystore "$ANDROID_KEYSTORE" -storepass testtest -keypass testtest -alias ferest \
    -keyalg RSA -keysize 2048 -validity 30 -dname "CN=Ferest test" 2>/dev/null
fi
export ANDROID_KEYSTORE_PASSWORD
"$TOOLS/apksigner" sign --ks "$ANDROID_KEYSTORE" --ks-key-alias ferest \
  --ks-pass env:ANDROID_KEYSTORE_PASSWORD --key-pass env:ANDROID_KEYSTORE_PASSWORD \
  --out dist/Ferest-Android.apk "$OUT/aligned.apk"
rm -f dist/Ferest-Android.apk.idsig
rm -rf "$OUT"
ls -lh dist/Ferest-Android.apk
