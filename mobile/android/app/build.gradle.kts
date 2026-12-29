plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
    id("org.jetbrains.kotlin.plugin.compose")
}

val requestedAar = providers.gradleProperty("controllerAar")
val controllerAar = rootProject.file(requestedAar.orElse("build/controller.aar").get())
if (requestedAar.isPresent && !controllerAar.isFile) {
    error("The requested controllerAar does not exist. Run gomobile bind first.")
}
val bound = controllerAar.isFile
val viewportGolden = rootProject.file("../../testdata/viewport-geometry-golden.json")

android {
    namespace = "org.landremote.controller"
    compileSdk = 35

    defaultConfig {
        applicationId = "org.landremote.controller"
        minSdk = 26
        targetSdk = 35
        versionCode = 3
        versionName = "0.3.2-alpha.2"
        ndk { abiFilters += "arm64-v8a" }
        testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner"
    }

    sourceSets.getByName("main") {
        java.srcDir(if (bound) "src/bound/java" else "src/unbound/java")
    }
    buildFeatures { compose = true }
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    testOptions {
        unitTests.all {
            it.systemProperty("controllerBound", bound.toString())
            it.systemProperty("viewportGolden", viewportGolden.absolutePath)
            val viewerGolden = viewportGolden.resolveSibling("viewer-pipe-v2-golden.json")
            it.systemProperty("viewerGolden", viewerGolden.absolutePath)
            it.inputs.files(viewportGolden, viewerGolden, viewportGolden.resolveSibling("unicode-policy-golden.json"))
        }
    }
}

kotlin {
    compilerOptions {
        jvmTarget.set(org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17)
    }
}

dependencies {
    if (bound) implementation(files(controllerAar))
    implementation(platform("androidx.compose:compose-bom:2024.12.01"))
    implementation("androidx.activity:activity-compose:1.9.3")
    implementation("androidx.compose.material3:material3")
    implementation("androidx.compose.foundation:foundation")
    implementation("androidx.lifecycle:lifecycle-runtime-ktx:2.8.7")
    implementation("androidx.core:core-ktx:1.15.0")

    testImplementation("junit:junit:4.13.2")
    testImplementation("org.json:json:20240303")
    androidTestImplementation("androidx.test.ext:junit:1.2.1")
    androidTestImplementation("androidx.test:runner:1.6.2")
    androidTestImplementation("androidx.test:core:1.6.1")
    androidTestImplementation(platform("androidx.compose:compose-bom:2024.12.01"))
    androidTestImplementation("androidx.compose.ui:ui-test-junit4")
}
