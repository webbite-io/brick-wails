Unicode true

####
## Please note: Template replacements don't work in this file. They are provided with default defines like
## mentioned underneath.
## If the keyword is not defined, "wails_tools.nsh" will populate them.
## If they are defined here, "wails_tools.nsh" will not touch them. This allows you to use this project.nsi manually
## from outside of Wails for debugging and development of the installer.
## 
## For development first make a wails nsis build to populate the "wails_tools.nsh":
## > wails build --target windows/amd64 --nsis
## Then you can call makensis on this file with specifying the path to your binary:
## For a AMD64 only installer:
## > makensis -DARG_WAILS_AMD64_BINARY=..\..\bin\app.exe
## For a ARM64 only installer:
## > makensis -DARG_WAILS_ARM64_BINARY=..\..\bin\app.exe
## For a installer with both architectures:
## > makensis -DARG_WAILS_AMD64_BINARY=..\..\bin\app-amd64.exe -DARG_WAILS_ARM64_BINARY=..\..\bin\app-arm64.exe
####
## The following information is taken from the wails_tools.nsh file, but they can be overwritten here.
####
## !define INFO_PROJECTNAME    "my-project" # Default "brick-ui"
## !define INFO_COMPANYNAME    "My Company" # Default "Webbite"
## !define INFO_PRODUCTNAME    "My Product Name" # Default "Brick Sync"
## !define INFO_PRODUCTVERSION "1.0.0"     # Default "0.1.0"
## !define INFO_COPYRIGHT      "(c) Now, My Company" # Default "© 2026, My Company"
###
## !define PRODUCT_EXECUTABLE  "Application.exe"      # Default "${INFO_PROJECTNAME}.exe"
## !define UNINST_KEY_NAME     "UninstKeyInRegistry"  # Default "${INFO_COMPANYNAME}${INFO_PRODUCTNAME}"
####
## !define REQUEST_EXECUTION_LEVEL "admin"            # Default "admin"  see also https://nsis.sourceforge.io/Docs/Chapter4.html
## !define WAILS_INSTALL_SCOPE     "user"             # Default "machine" - set to "user" for per-user install ($LOCALAPPDATA) without UAC prompt
# The app was called "Webbite Brick" before it was "Brick Sync". The uninstall
# key keeps the old name so an update finds the earlier install, replaces it
# in place (InstallDirRegKey below) and its entry in Installed apps, rather
# than putting a second copy next to it. Fresh installs go to "Brick Sync".
!define UNINST_KEY_NAME "WebbiteWebbite Brick"
!define BRICK_OLD_PRODUCTNAME "Webbite Brick"
####
## Include the wails tools
####
!include "wails_tools.nsh"
!include "LogicLib.nsh"

####
## Brick's own additions. Brick ships per-user (`make package-windows-installer`
## passes WAILS_INSTALL_SCOPE=user): it lands in %LOCALAPPDATA%\Programs without
## a UAC prompt, and everything below is the installing user's.
####
# The event a running Brick waits on to quit (quitEventName in
# quitsignal_windows.go); keep the two in step.
!define BRICK_QUIT_EVENT "Local\WebbiteBrickQuit"
# The Run value "Start at Login" writes (runValueName in startatlogin_windows.go);
# keep the two in step. It keeps the app's old name, so turning it on in an
# earlier version still counts after an update.
!define BRICK_RUN_VALUE "Webbite Brick"
# The app's own settings key (chosenKeyPath in startatlogin_windows.go).
!define BRICK_SETTINGS_KEY "Software\Webbite\Brick"

# Asks a running Brick to quit, so its .exe can be replaced or removed: it sets
# BRICK_QUIT_EVENT, which Brick quits on the way the tray's "Quit Brick" does
# (stopping the sync cleanly), and waits up to 15 seconds for it to go — the
# event disappears with the last process holding it. Whatever is still running
# after that (hung, or a build that predates the event) is stopped the hard way.
!macro brick.closeRunningApp
    System::Call 'kernel32::OpenEventW(i 0x0002, i 0, w "${BRICK_QUIT_EVENT}") p .r0'
    ${If} $0 P<> 0
        DetailPrint "Asking ${INFO_PRODUCTNAME} to quit..."
        System::Call 'kernel32::SetEvent(p r0)'
        System::Call 'kernel32::CloseHandle(p r0)'
        StrCpy $1 0
        ${Do}
            Sleep 250
            IntOp $1 $1 + 1
            System::Call 'kernel32::OpenEventW(i 0x00100000, i 0, w "${BRICK_QUIT_EVENT}") p .r0'
            ${If} $0 P= 0
                ${Break}
            ${EndIf}
            System::Call 'kernel32::CloseHandle(p r0)'
        ${LoopUntil} $1 >= 60
    ${EndIf}
    nsExec::Exec '"$SYSDIR\taskkill.exe" /F /IM "${PRODUCT_EXECUTABLE}"'
    Pop $0
    # Give Windows a moment to release the .exe.
    Sleep 500
!macroend

# Brick documents: the pointer files a Brick package syncs as, such as a
# Webbite Write .wdoc, which the app opens in the browser (openfile.go). Each
# gets a ProgID with its icon (build/filetypes) and an open command that hands
# the file to brick-ui.exe. Under SHCTX, which wails.setShellContext points at
# the installing user for a per-user install. Keep in step with
# build/darwin/Info.plist and build/filetypes/webbite-brick.xml.
!macro brick.associateFileType EXT PROGID DESCRIPTION ICON
    File "/oname=${ICON}" "..\..\filetypes\${ICON}"
    WriteRegStr SHCTX "Software\Classes\.${EXT}" "" "${PROGID}"
    WriteRegStr SHCTX "Software\Classes\.${EXT}\OpenWithProgids" "${PROGID}" ""
    WriteRegStr SHCTX "Software\Classes\${PROGID}" "" "${DESCRIPTION}"
    WriteRegStr SHCTX "Software\Classes\${PROGID}\DefaultIcon" "" "$INSTDIR\${ICON}"
    WriteRegStr SHCTX "Software\Classes\${PROGID}\shell\open\command" "" '"$INSTDIR\${PRODUCT_EXECUTABLE}" "%1"'
!macroend

# Takes the extension back only while it still points at Brick's ProgID, so
# whatever else the user has since set it to stays.
!macro brick.unassociateFileType EXT PROGID ICON
    ReadRegStr $0 SHCTX "Software\Classes\.${EXT}" ""
    ${If} $0 == "${PROGID}"
        DeleteRegValue SHCTX "Software\Classes\.${EXT}" ""
    ${EndIf}
    DeleteRegValue SHCTX "Software\Classes\.${EXT}\OpenWithProgids" "${PROGID}"
    DeleteRegKey /ifempty SHCTX "Software\Classes\.${EXT}\OpenWithProgids"
    DeleteRegKey /ifempty SHCTX "Software\Classes\.${EXT}"
    DeleteRegKey SHCTX "Software\Classes\${PROGID}"
    Delete "$INSTDIR\${ICON}"
!macroend

!macro brick.associateFiles
    !insertmacro brick.associateFileType "wdoc" "Webbite.WriteDoc" "Webbite Write Document" "wdoc.ico"
    !insertmacro brick.associateFileType "webbite" "Webbite.Package" "Webbite Document" "webbite.ico"
    # Tells Explorer, so the new icons and open command take effect now.
    System::Call 'shell32::SHChangeNotify(i 0x08000000, i 0, p 0, p 0)'
!macroend

!macro brick.unassociateFiles
    !insertmacro brick.unassociateFileType "wdoc" "Webbite.WriteDoc" "wdoc.ico"
    !insertmacro brick.unassociateFileType "webbite" "Webbite.Package" "webbite.ico"
    System::Call 'shell32::SHChangeNotify(i 0x08000000, i 0, p 0, p 0)'
!macroend

# The version information for this two must consist of 4 parts
VIProductVersion "${INFO_PRODUCTVERSION}.0"
VIFileVersion    "${INFO_PRODUCTVERSION}.0"

VIAddVersionKey "CompanyName"     "${INFO_COMPANYNAME}"
VIAddVersionKey "FileDescription" "${INFO_PRODUCTNAME} Installer"
VIAddVersionKey "ProductVersion"  "${INFO_PRODUCTVERSION}"
VIAddVersionKey "FileVersion"     "${INFO_PRODUCTVERSION}"
VIAddVersionKey "LegalCopyright"  "${INFO_COPYRIGHT}"
VIAddVersionKey "ProductName"     "${INFO_PRODUCTNAME}"

# Enable HiDPI support. https://nsis.sourceforge.io/Reference/ManifestDPIAware
ManifestDPIAware true

!include "MUI.nsh"

!define MUI_ICON "..\icon.ico"
!define MUI_UNICON "..\icon.ico"
# !define MUI_WELCOMEFINISHPAGE_BITMAP "resources\leftimage.bmp" #Include this to add a bitmap on the left side of the Welcome Page. Must be a size of 164x314
!define MUI_FINISHPAGE_NOAUTOCLOSE # Wait on the INSTFILES page so the user can take a look into the details of the installation steps
!define MUI_FINISHPAGE_RUN "$INSTDIR\${PRODUCT_EXECUTABLE}" # Offer to start Brick once installed (checked by default).
!define MUI_FINISHPAGE_RUN_TEXT "Start ${INFO_PRODUCTNAME}"
!define MUI_ABORTWARNING # This will warn the user if they exit from the installer.

!insertmacro MUI_PAGE_WELCOME # Welcome to the installer page.
# !insertmacro MUI_PAGE_LICENSE "resources\eula.txt" # Adds a EULA page to the installer
!insertmacro MUI_PAGE_DIRECTORY # In which folder install page.
!insertmacro MUI_PAGE_INSTFILES # Installing page.
!insertmacro MUI_PAGE_FINISH # Finished installation page.

!insertmacro MUI_UNPAGE_INSTFILES # Uninstalling page

!insertmacro MUI_LANGUAGE "English" # Set the Language of the installer

## The following two statements can be used to sign the installer and the uninstaller. The path to the binaries are provided in %1
#!uninstfinalize 'signtool --file "%1"'
#!finalize 'signtool --file "%1"'

Name "${INFO_PRODUCTNAME}"
OutFile "..\..\..\bin\${INFO_PROJECTNAME}-${ARCH}-installer.exe" # Name of the installer's file.
!if "${WAILS_INSTALL_SCOPE}" == "user"
    InstallDir "$LOCALAPPDATA\Programs\${INFO_PRODUCTNAME}"
    # An update goes wherever the previous install went.
    InstallDirRegKey HKCU "${UNINST_KEY}" "InstallLocation"
!else
    InstallDir "$PROGRAMFILES64\${INFO_COMPANYNAME}\${INFO_PRODUCTNAME}"
!endif
ShowInstDetails show # This will always show the installation details.

Function .onInit
   !insertmacro wails.checkArchitecture
FunctionEnd

Section
    !insertmacro wails.setShellContext

    !insertmacro wails.webview2runtime

    !insertmacro brick.closeRunningApp

    SetOutPath $INSTDIR
    
    !insertmacro wails.files

    # Brick lives in the tray, so a Start menu entry is all it needs: no
    # desktop shortcut.
    CreateShortcut "$SMPROGRAMS\${INFO_PRODUCTNAME}.lnk" "$INSTDIR\${PRODUCT_EXECUTABLE}"
    # The shortcut an install from before the rename left.
    Delete "$SMPROGRAMS\${BRICK_OLD_PRODUCTNAME}.lnk"

    !insertmacro wails.associateFiles
    !insertmacro brick.associateFiles
    !insertmacro wails.associateCustomProtocols
    
    !insertmacro wails.writeUninstaller
    !if "${WAILS_INSTALL_SCOPE}" == "user"
        WriteRegStr HKCU "${UNINST_KEY}" "InstallLocation" "$INSTDIR"
    !endif
SectionEnd

Section "uninstall" 
    !insertmacro wails.setShellContext

    !insertmacro brick.closeRunningApp

    RMDir /r "$AppData\${PRODUCT_EXECUTABLE}" # Remove the WebView2 DataPath

    RMDir /r $INSTDIR

    Delete "$SMPROGRAMS\${INFO_PRODUCTNAME}.lnk"
    Delete "$SMPROGRAMS\${BRICK_OLD_PRODUCTNAME}.lnk"

    # "Start at Login", including the switch Task Manager or Settings may have
    # left for it, and the app's own settings key.
    DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "${BRICK_RUN_VALUE}"
    DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run" "${BRICK_RUN_VALUE}"
    DeleteRegKey HKCU "${BRICK_SETTINGS_KEY}"

    !insertmacro wails.unassociateFiles
    !insertmacro brick.unassociateFiles
    !insertmacro wails.unassociateCustomProtocols

    !insertmacro wails.deleteUninstaller
SectionEnd
