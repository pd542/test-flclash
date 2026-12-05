#!/usr/bin/env bash
# 在 x86_64 Linux 主机上打 FlClash 安卓包。
#
# 本仓库的安卓核心由 gomobile 现场编译（android/core/build.gradle.kts），
# Dart 侧由 Flutter 工具链编译，Rust 插件由 pubspec 的 hooks 在 pub get 阶段编译。
# 三者缺一不可，所以这个脚本按依赖顺序做一遍。
#
# 用法：
#   ./build-android-apk.sh                 # 只打 arm64（体积最小，覆盖绝大多数手机）
#   ABIS=all ./build-android-apk.sh        # armv7 + arm64 + x86_64
#   ABIS=arm64,x64 ./build-android-apk.sh  # 指定
set -euo pipefail

ROOT=$(cd "$(dirname "$0")" && pwd)
cd "$ROOT"

FLUTTER_SDK=${FLUTTER_SDK:-$HOME/flutter}
ANDROID_SDK=${ANDROID_SDK:-$HOME/Android/Sdk}
NDK_VERSION=$(sed -n 's/^ndkVersion = "\(.*\)"/\1/p' android/gradle/libs.versions.toml)
ANDROID_NDK=${ANDROID_NDK:-$ANDROID_SDK/ndk/$NDK_VERSION}
RUST_TOOLCHAIN=$(sed -n 's/^channel = "\(.*\)"/\1/p' plugins/rust_api/rust/rust-toolchain.toml)
ABIS=${ABIS:-arm64}

log() { printf '\n\033[1m==> %s\033[0m\n' "$*"; }
die() { printf '\n\033[31m!! %s\033[0m\n' "$*" >&2; exit 1; }

# ---------------------------------------------------------------- 0. 前置检查
log "检查工具链"
for bin in git go flutter cargo rustup java; do
	command -v "$bin" >/dev/null || die "缺少 $bin。Go 需 ≥ core/go.mod 的 go 版本，Flutter 需 ≥ 3.50（Dart ≥ 3.10）"
done
[ -d "$ANDROID_SDK" ] || die "找不到 Android SDK：$ANDROID_SDK"
[ -d "$ANDROID_NDK" ] || die "找不到 NDK $NDK_VERSION：$ANDROID_NDK（sdkmanager \"ndk;$NDK_VERSION\"）"
[ -d "$FLUTTER_SDK" ] || die "找不到 Flutter SDK：$FLUTTER_SDK"

go version
flutter --version | head -2
cargo --version

# ---------------------------------------------------------------- 1. 子模块
# 两个子模块在 .gitmodules 里是 SSH 地址，没有密钥时会留下空目录
log "同步子模块"
git -c url."https://github.com/".insteadOf="git@github.com:" \
	submodule update --init --recursive --depth 1

# ---------------------------------------------------------------- 2. local.properties
# android/settings.gradle.kts 第一件事就是读 local.properties 的 flutter.sdk，
# 没有它 Gradle 连配置阶段都过不去
log "写入 android/local.properties"
cat >android/local.properties <<EOF
sdk.dir=$ANDROID_SDK
flutter.sdk=$FLUTTER_SDK
EOF

# ---------------------------------------------------------------- 3. Rust 工具链
# plugins/rust_api 的 hook 在 pub get 阶段就会编译，且 rust-toolchain.toml 钉了版本
log "准备 Rust $RUST_TOOLCHAIN 与安卓 target"
rustup toolchain install "$RUST_TOOLCHAIN" --profile minimal --no-self-update
rustup target add --toolchain "$RUST_TOOLCHAIN" \
	aarch64-linux-android armv7-linux-androideabi x86_64-linux-android

# ---------------------------------------------------------------- 4. Dart 依赖
# 会触发 pubspec 的 hooks：setup.build_assets 与 rust_api.build_assets
log "flutter pub get（会编译 Rust 插件，首次较慢）"
flutter pub get

# ---------------------------------------------------------------- 5. 生成代码
log "生成 l10n / frb 等派生代码"
make gen

# ---------------------------------------------------------------- 6. 打包
case "$ABIS" in
all) PLATFORMS="android-arm,android-arm64,android-x64" ;;
*) PLATFORMS=$(echo "$ABIS" | sed 's/armv7/android-arm/g; s/arm64/android-arm64/g; s/x64/android-x64/g; s/,/,/g') ;;
esac

# target-platform 同时决定 Flutter 的 ABI 与 :core 的 gomobile target
log "flutter build apk --release --target-platform $PLATFORMS"
flutter build apk --release --target-platform "$PLATFORMS"

log "产物"
find build/app/outputs/flutter-apk -name "*.apk" -printf '%p  %s bytes\n' 2>/dev/null ||
	die "没有找到 APK，检查上面的日志"
