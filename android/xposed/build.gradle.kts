plugins {
    id("com.android.application")
}

android {
    namespace = "com.sagisawa.gbfaccelerator.xposed"
    compileSdk = 35

    defaultConfig {
        applicationId = "com.sagisawa.gbfaccelerator.xposed"
        minSdk = 26
        targetSdk = 35
        versionCode = 10
        versionName = "2.6.2"
    }

    val ciKeystorePath = System.getenv("ANDROID_KEYSTORE_PATH")?.trim().orEmpty()
    val hasCiKeystore = ciKeystorePath.isNotEmpty()

    signingConfigs {
        if (hasCiKeystore) {
            create("ciRelease") {
                val ksFile = file(ciKeystorePath)
                require(ksFile.exists() && ksFile.isFile) {
                    "ANDROID_KEYSTORE_PATH points to a missing file: ${ksFile.absolutePath}"
                }
                storeFile = ksFile
                storePassword = System.getenv("ANDROID_KEYSTORE_PASSWORD")?.takeIf { it.isNotEmpty() } ?: "android"
                keyAlias = System.getenv("ANDROID_KEY_ALIAS")?.takeIf { it.isNotEmpty() } ?: "androiddebugkey"
                keyPassword = System.getenv("ANDROID_KEY_PASSWORD")?.takeIf { it.isNotEmpty() } ?: storePassword
            }
        }
    }

    buildTypes {
        release {
            isMinifyEnabled = false
            signingConfig = if (hasCiKeystore) {
                signingConfigs.getByName("ciRelease")
            } else {
                signingConfigs.getByName("debug")
            }
            proguardFiles(
                getDefaultProguardFile("proguard-android-optimize.txt"),
                "proguard-rules.pro"
            )
        }
        debug {
            isMinifyEnabled = false
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    packaging {
        jniLibs {
            useLegacyPackaging = true
        }
    }

    testOptions {
        unitTests.isReturnDefaultValues = true
    }
}

dependencies {
    compileOnly("io.github.libxposed:api:102.0.0")
    implementation("androidx.annotation:annotation:1.8.0")
    implementation("androidx.webkit:webkit:1.12.0")
    testImplementation("junit:junit:4.13.2")
}

val buildGoCore = tasks.register<Exec>("buildGoCore") {
    val engineDir = rootProject.projectDir.parentFile.resolve("engine")
    workingDir = engineDir
    environment("GOOS", "android")
    environment("GOARCH", "arm64")
    environment("CGO_ENABLED", "0")
    commandLine("go", "build", "-trimpath", "-ldflags=-s -w", "-o", file("src/main/jniLibs/arm64-v8a/libgbfcore.so").absolutePath, ".")
}

tasks.named("preBuild") {
    dependsOn(buildGoCore)
}
