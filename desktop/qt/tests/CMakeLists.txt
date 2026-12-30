find_package(Qt6 6.8 REQUIRED COMPONENTS Test Network)
add_executable(assist_invite_test assist_invite_test.cpp)
target_link_libraries(assist_invite_test PRIVATE desktop_shell Qt6::Test)
add_test(NAME qt_assist_invite COMMAND assist_invite_test)
foreach(test IN ITEMS desktop_instance frameless_win)
    add_executable(${test}_test ${test}_test.cpp)
    target_link_libraries(${test}_test PRIVATE desktop_shell Qt6::Test)
    add_test(NAME qt_${test} COMMAND ${test}_test -o -,txt -o ${test}.txt,txt)
    set_tests_properties(qt_${test} PROPERTIES TIMEOUT 45 ENVIRONMENT
        "QT_QPA_PLATFORM=offscreen;QT_QUICK_BACKEND=software;QT_QPA_FONTDIR=$ENV{WINDIR}/Fonts")
endforeach()
add_test(NAME qt_components
    COMMAND "$<TARGET_FILE_DIR:Qt6::Core>/qmltestrunner.exe" -platform offscreen
        -input "${CMAKE_CURRENT_SOURCE_DIR}/../../components/tests" -o -,txt -o components.txt,txt)
set_tests_properties(qt_components PROPERTIES TIMEOUT 30 ENVIRONMENT
    "QT_QUICK_BACKEND=software;QT_QUICK_CONTROLS_STYLE=Basic;QML_DISABLE_DISK_CACHE=1;QT_QPA_FONTDIR=$ENV{WINDIR}/Fonts")
set(LANDREMOTE_PIPE_GOLDEN "${CMAKE_CURRENT_SOURCE_DIR}/../../../testdata/viewer-pipe-v2-golden.json"
    CACHE FILEPATH "Go/Qt viewer pipe fixture")
add_executable(viewer_pipe_test viewer_pipe_test.cpp)
target_link_libraries(viewer_pipe_test PRIVATE desktop_shell Qt6::Test Qt6::Network)
target_compile_definitions(viewer_pipe_test PRIVATE PIPE_GOLDEN="${LANDREMOTE_PIPE_GOLDEN}")
add_test(NAME qt_viewer_pipe_v2 COMMAND viewer_pipe_test)

add_executable(presenter_formats_test ../../decoder/tests/presenter_formats_test.cpp)
target_link_libraries(presenter_formats_test PRIVATE LandRemote::QtSurfaceDecoder Qt6::Test d3d11)
add_test(NAME qt_presenter_formats COMMAND presenter_formats_test)

# Only this frozen fixture inspects the old texture-private metadata.
add_executable(decoder_recovery_test decoder_recovery_test.cpp ../../decoder/nv12_presenter.cpp)
target_compile_definitions(decoder_recovery_test PRIVATE LANDREMOTE_RECOVERY_TEST_METADATA _WIN32_WINNT=0x0A00)
target_link_libraries(decoder_recovery_test PRIVATE LandRemote::QtSurfaceDecoder Qt6::Test d3d11)
add_test(NAME qt_decoder_recovery COMMAND decoder_recovery_test)
set_tests_properties(qt_decoder_recovery PROPERTIES TIMEOUT 45 ENVIRONMENT
    "QT_QPA_PLATFORM=offscreen;QT_QUICK_BACKEND=software")
add_executable(viewport_surface_test viewport_surface_test.cpp ../shell.qrc)
target_link_libraries(viewport_surface_test PRIVATE desktop_shell Qt6::Test d3d11)
# A process has one Quick backend. Exercise the actual QML window on the
# software backend separately from D3D11 RenderControl texture tests.
add_test(NAME qt_viewport_surface COMMAND viewport_surface_test negotiatedTelemetry missingDevice
    decoderTeardown missingReplacement lateSwap displayVeilAndPanKeys fullscreenPan cropAndPan)
add_test(NAME qt_viewer_chrome COMMAND viewport_surface_test chromeEscAndVeil)
set_tests_properties(qt_viewer_chrome PROPERTIES TIMEOUT 30 ENVIRONMENT
    "QT_QPA_PLATFORM=offscreen;QT_QUICK_BACKEND=software;QT_QUICK_CONTROLS_STYLE=Basic;QML_DISABLE_DISK_CACHE=1;QT_QPA_FONTDIR=$ENV{WINDIR}/Fonts")
set_tests_properties(qt_viewport_surface PROPERTIES TIMEOUT 30 ENVIRONMENT
    "QT_QPA_PLATFORM=offscreen;QT_QUICK_BACKEND=rhi;QT_SCALE_FACTOR=1")
# Deliberately separate from the deployable executable (never install this target).
add_executable(synthetic_bridge fake_bridge.cpp)
target_link_libraries(synthetic_bridge PRIVATE Qt6::Core)
set_target_properties(synthetic_bridge PROPERTIES OUTPUT_NAME landremote)
add_executable(shell_test shell_test.cpp ../shell.qrc)
target_link_libraries(shell_test PRIVATE desktop_shell Qt6::Test Qt6::Network)
add_dependencies(shell_test synthetic_bridge landremote-qt)
foreach(group IN ITEMS protocol lifecycle viewer updater update_controls signal file_manager managed assist)
    if(group STREQUAL assist)
        set(cases assistState assistViewer assistActions assistWorkspace assistInbound)
    elseif(group STREQUAL protocol)
        set(cases viewerShortcuts serviceController serviceRestart serviceUnconfigured residentConflict audioOutputPreferences workbenchMedia actions transfers unsupportedPolicy foregroundDenied staleWhilePolling terminalFailures retrySnapshot resident sharedPreferences)
    elseif(group STREQUAL file_manager)
        set(cases fileManager)
    elseif(group STREQUAL signal)
        set(cases signalDraft signalICE signalDiagnostics pairWizard signalHotReload peerManagement hostGroupWorkspace bidirectionalPairing)
    elseif(group STREQUAL managed)
        set(cases managedBlocked managedApproval managedPair managedViewer managedMaintenance managedSignalNotice)
    elseif(group STREQUAL updater)
        set(cases updateDefaults updateWorkflow settingsDraft hostClipboardFailure updateDraft qmlViews)
    elseif(group STREQUAL update_controls)
        set(cases updateToolbar updateIntent updateAutomation updateResume updateLegacy
            updateDraftConflict updateAutomationShutdown updateBackground updateReleaseRepo)
    elseif(group STREQUAL viewer)
        set(cases wireFormat pointerMovePacing pointerMoveCoalescing viewerLifecycle fullscreenWithoutPresentation viewerMenu viewerAudioOutput viewerClipboard viewerCursorMode viewerV2 viewerMediaAndHud viewerViewport viewerGeometry)
    else()
        set(cases composedWindow workbenchDesign firstClose closeFailure modalPriority trayAndRestore cancelReveal emptyAndHide hideAfterRejectedAction
            ordinaryClose systemShutdown waitForShutdown stableShutdownVerdict shutdownInFlight stuckChild frontEndEof)
    endif()
    add_test(NAME qt_shell_${group} COMMAND shell_test ${cases} -o -,txt -o shell_${group}.txt,txt)
    set_tests_properties(qt_shell_${group} PROPERTIES TIMEOUT 45 ENVIRONMENT
        "SYNTHETIC_SHELL_UNDER_TEST=$<TARGET_FILE:landremote-qt>;QT_QPA_PLATFORM=offscreen;QT_QUICK_BACKEND=software;QT_QUICK_CONTROLS_STYLE=Basic;QML_DISABLE_DISK_CACHE=1;QT_QPA_FONTDIR=$ENV{WINDIR}/Fonts")
endforeach()

add_test(NAME qt_viewer_fractional_dpi COMMAND shell_test viewerGeometry)
set_tests_properties(qt_viewer_fractional_dpi PROPERTIES TIMEOUT 30 ENVIRONMENT
    "QT_QPA_PLATFORM=offscreen;QT_SCALE_FACTOR=1.25;QT_QUICK_BACKEND=software;QT_QUICK_CONTROLS_STYLE=Basic;QML_DISABLE_DISK_CACHE=1;QT_QPA_FONTDIR=$ENV{WINDIR}/Fonts")

set(LANDREMOTE_PATTERN_60 "" CACHE FILEPATH "Optional pinned local 60-AU recording for the private-desktop viewer replay")
if(LANDREMOTE_PATTERN_60)
    target_compile_definitions(shell_test PRIVATE LANDREMOTE_VIEWER_REPLAY)
    target_sources(shell_test PRIVATE ../../decoder/tests/fixture.cpp)
    add_test(NAME qt_viewer_replay COMMAND shell_test privateDesktopReplay)
    set_tests_properties(qt_viewer_replay PROPERTIES TIMEOUT 45 ENVIRONMENT
        "LANDREMOTE_TEST_CORPUS=${LANDREMOTE_PATTERN_60};QT_QPA_PLATFORM=offscreen;QT_QUICK_BACKEND=software")
endif()

# Only this case uses windows QPA. Its synthetic main window is never shown.
add_test(NAME qt_shell_native_marker COMMAND shell_test nativeMarker restartManager -o -,txt -o shell_native_marker.txt,txt)
set_tests_properties(qt_shell_native_marker PROPERTIES TIMEOUT 30 ENVIRONMENT
    "QT_QPA_PLATFORM=windows;QT_QUICK_BACKEND=software;QT_QUICK_CONTROLS_STYLE=Basic;QML_DISABLE_DISK_CACHE=1")

set(scale_100 1)
set(scale_125 1.25)
set(scale_150 1.5)
set(scale_200 2)
foreach(dpi IN ITEMS 100 125 150 200)
    add_test(NAME qt_viewer_hud_dpi_${dpi} COMMAND shell_test viewerMediaAndHud)
    set_tests_properties(qt_viewer_hud_dpi_${dpi} PROPERTIES TIMEOUT 30 ENVIRONMENT
        "QT_QPA_PLATFORM=offscreen;QT_SCALE_FACTOR=${scale_${dpi}};QT_QUICK_BACKEND=software;QT_QUICK_CONTROLS_STYLE=Basic;QML_DISABLE_DISK_CACHE=1;QT_QPA_FONTDIR=$ENV{WINDIR}/Fonts")
endforeach()

get_property(isolatedTests DIRECTORY PROPERTY TESTS)
foreach(test IN LISTS isolatedTests)
    string(RANDOM LENGTH 32 ALPHABET 0123456789abcdef isolatedKey)
    set_property(TEST ${test} APPEND PROPERTY ENVIRONMENT "LANDREMOTE_INSTANCE_KEY=ctest-${isolatedKey}" "QT_FORCE_STDERR_LOGGING=1")
endforeach()
