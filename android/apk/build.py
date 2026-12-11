"""Build and sign CloudLatch-Bridge-arm64.apk embedding cloudlatch-agent-android-arm64."""
import argparse
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
from zipfile import ZIP_DEFLATED, ZIP_STORED, ZipFile

SRC = Path(__file__).resolve().parent


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--sdk", required=True, type=Path)
    parser.add_argument("--java", required=True, type=Path)
    parser.add_argument("--agent-bin", required=True, type=Path)
    parser.add_argument("--out", required=True, type=Path)
    parser.add_argument("--keystore", required=True, type=Path)
    parser.add_argument("--build-tools", default="35.0.0")
    parser.add_argument("--platform", default="android-35")
    parser.add_argument("--debug", action="store_true")
    args = parser.parse_args()

    if not args.agent_bin.is_file():
        parser.error("agent binary not found")
    env = dict(os.environ, JAVA_HOME=str(args.java.resolve()),
               PATH=str(args.java.resolve() / "bin") + os.pathsep + os.environ["PATH"])
    if args.debug:
        env["CLOUDLATCH_SIGN_PASSWORD"] = "android"

    android_jar = args.sdk / "platforms" / args.platform / "android.jar"
    bt = args.sdk / "build-tools" / args.build_tools
    java_bin = args.java / "bin"

    def run(directory, binary, *items):
        for name in (binary, binary + ".exe", binary + ".bat"):
            exe = directory / name
            if exe.is_file():
                subprocess.run([str(exe), *(str(x) for x in items)], env=env, check=True)
                return
        raise FileNotFoundError(binary)

    if args.debug and not args.keystore.exists():
        args.keystore.parent.mkdir(parents=True, exist_ok=True)
        run(java_bin, "keytool", "-genkeypair", "-keystore", args.keystore, "-alias", "cloudlatch",
            "-keyalg", "RSA", "-keysize", "2048", "-validity", "10000",
            "-dname", "CN=CloudLatch Bridge Debug",
            "-storepass:env", "CLOUDLATCH_SIGN_PASSWORD", "-keypass:env", "CLOUDLATCH_SIGN_PASSWORD")

    with tempfile.TemporaryDirectory(prefix="cloudlatch-apk-") as work:
        p = Path(work)
        classes, dex = p / "classes", p / "dex"
        classes.mkdir()
        dex.mkdir()
        stub = p / "unsigned.apk"
        debug_flag = ("--debug-mode",) if args.debug else ()
        run(bt, "aapt2", "link", "-I", android_jar, "--manifest", SRC / "AndroidManifest.xml",
            "--min-sdk-version", "30", "--target-sdk-version", "34",
            "--version-code", "1", "--version-name", "1.0.0", *debug_flag, "-o", stub)
        run(java_bin, "javac", "--release", "8", "-encoding", "UTF-8", "-classpath", android_jar,
            "-d", classes, *sorted((SRC / "src").rglob("*.java")))
        with ZipFile(p / "classes.jar", "w", ZIP_DEFLATED) as jar:
            for item in classes.rglob("*.class"):
                jar.write(item, item.relative_to(classes).as_posix())
        run(bt, "d8", "--min-api", "30", "--lib", android_jar, "--output", dex, p / "classes.jar")
        binary = args.agent_bin.read_bytes()
        with ZipFile(stub, "a") as apk:
            for item in sorted(dex.glob("classes*.dex")):
                apk.write(item, item.name, ZIP_DEFLATED)
            apk.writestr("lib/arm64-v8a/libcloudlatch_agent.so", binary, ZIP_STORED)
        aligned, final = p / "aligned.apk", p / "final.apk"
        run(bt, "zipalign", "-P", "16", "-f", "4", stub, aligned)
        run(bt, "apksigner", "sign", "--ks", args.keystore, "--ks-key-alias", "cloudlatch",
            "--ks-pass", "env:CLOUDLATCH_SIGN_PASSWORD", "--key-pass", "env:CLOUDLATCH_SIGN_PASSWORD",
            "--out", final, aligned)
        args.out.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(final, args.out)
        print("Built:", args.out.resolve())


if __name__ == "__main__":
    main()
