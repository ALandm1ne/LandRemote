; Simplified Chinese for Inno Setup 6.5 and later
[LangOptions]
LanguageName=简体中文
LanguageID=$0804
LanguageCodePage=936
DialogFontName=Microsoft YaHei UI
DialogFontSize=9
WelcomeFontName=Microsoft YaHei UI
WelcomeFontSize=12

[Messages]
SetupAppTitle=安装程序
SetupWindowTitle=安装 %1
UninstallAppTitle=卸载程序
UninstallAppFullTitle=卸载 %1
InformationTitle=提示
ConfirmTitle=确认
ErrorTitle=错误

; 启动与系统要求
SetupLdrStartupMessage=即将安装 %1。是否继续？
LdrCannotCreateTemp=无法创建临时文件，安装已中止
LdrCannotExecTemp=无法运行临时目录中的文件，安装已中止
HelpTextNote=
LastErrorMessage=%1。%n%n错误 %2：%3
SetupFileMissing=安装目录中缺少文件 %1。请修复此问题或重新下载安装包。
SetupFileCorrupt=安装文件已损坏。请重新下载安装包。
SetupFileCorruptOrWrongVer=安装文件已损坏或与此版本的安装程序不兼容。请修复此问题或重新下载安装包。
InvalidParameter=命令行中包含无效参数：%n%n%1
SetupAlreadyRunning=安装程序已在运行。
WindowsVersionNotSupported=此程序不支持当前的 Windows 版本。
WindowsServicePackRequired=此程序需要 %1 Service Pack %2 或更高版本。
NotOnThisPlatform=此程序无法在 %1 上运行。
OnlyOnThisPlatform=此程序只能在 %1 上运行。
OnlyOnTheseArchitectures=此程序只能安装在适用于以下处理器架构的 Windows 系统上：%n%n%1
WinVersionTooLowError=此程序需要 %1 版本 %2 或更高版本。
WinVersionTooHighError=此程序无法安装在 %1 版本 %2 或更高版本上。
AdminPrivilegesRequired=请以管理员身份登录后再安装此程序。
PowerUserPrivilegesRequired=请以管理员或高级用户组成员的身份登录后再安装此程序。
SetupAppRunningError=安装程序检测到 %1 正在运行。%n%n请关闭该程序的所有实例，然后单击“确定”继续，或单击“取消”退出。
UninstallAppRunningError=卸载程序检测到 %1 正在运行。%n%n请关闭该程序的所有实例，然后单击“确定”继续，或单击“取消”退出。

PrivilegesRequiredOverrideTitle=选择安装模式
PrivilegesRequiredOverrideInstruction=请选择安装模式
PrivilegesRequiredOverrideText1=可以为所有用户安装 %1（需要管理员权限），也可以仅为当前用户安装。
PrivilegesRequiredOverrideText2=可以仅为当前用户安装 %1，也可以为所有用户安装（需要管理员权限）。
PrivilegesRequiredOverrideAllUsers=为所有用户安装(&A)
PrivilegesRequiredOverrideAllUsersRecommended=为所有用户安装（推荐）(&A)
PrivilegesRequiredOverrideCurrentUser=仅为当前用户安装(&M)
PrivilegesRequiredOverrideCurrentUserRecommended=仅为当前用户安装（推荐）(&M)
ErrorCreatingDir=安装程序无法创建目录“%1”
ErrorTooManyFilesInDir=目录“%1”中的文件过多，无法创建新文件

; 通用对话框与按钮
ExitSetupTitle=退出安装程序
ExitSetupMessage=安装尚未完成。现在退出将无法完成安装。%n%n您可以稍后重新运行安装程序以完成安装。%n%n确定要退出安装程序吗？
AboutSetupMenuItem=关于安装程序(&A)…
AboutSetupTitle=关于安装程序
AboutSetupMessage=%1 版本 %2%n%3%n%n%1 主页：%n%4
AboutSetupNote=
TranslatorNote=
ButtonBack=< 上一步(&B)
ButtonNext=下一步(&N) >
ButtonInstall=安装(&I)
ButtonOK=确定
ButtonCancel=取消
ButtonYes=是(&Y)
ButtonYesToAll=全部选是(&A)
ButtonNo=否(&N)
ButtonNoToAll=全部选否(&O)
ButtonFinish=完成(&F)
ButtonBrowse=浏览(&B)…
ButtonWizardBrowse=浏览(&R)…
ButtonNewFolder=新建文件夹(&M)
SelectLanguageTitle=选择安装语言
SelectLanguageLabel=请选择安装过程中使用的语言。
ClickNext=单击“下一步”继续，或单击“取消”退出安装程序。
BeveledLabel=
BrowseDialogTitle=浏览文件夹
BrowseDialogLabel=请在下方列表中选择文件夹，然后单击“确定”。
NewFolderName=新建文件夹

; 欢迎、密码与许可协议
WelcomeLabel1=欢迎使用 [name] 安装向导
WelcomeLabel2=即将在您的计算机上安装 [name/ver]。%n%n建议先关闭其他所有应用程序，再继续安装。
WizardPassword=密码
PasswordLabel1=此安装程序受密码保护。
PasswordLabel3=请输入密码，然后单击“下一步”继续。密码区分大小写。
PasswordEditLabel=密码(&P)：
IncorrectPassword=密码错误，请重试。
WizardLicense=许可协议
LicenseLabel=请先阅读以下重要信息，再继续安装。
LicenseLabel3=请阅读以下许可协议。您必须接受协议条款才能继续安装。
LicenseAccepted=我接受协议(&A)
LicenseNotAccepted=我不接受协议(&D)
WizardInfoBefore=信息
InfoBeforeLabel=请先阅读以下重要信息，再继续安装。
InfoBeforeClickLabel=阅读完毕后，请单击“下一步”继续。
WizardInfoAfter=信息
InfoAfterLabel=请先阅读以下重要信息，再继续。
InfoAfterClickLabel=阅读完毕后，请单击“下一步”继续。
WizardUserInfo=用户信息
UserInfoDesc=请输入您的信息。
UserInfoName=用户名(&U)：
UserInfoOrg=组织(&O)：
UserInfoSerial=序列号(&S)：
UserInfoNameRequired=请输入用户名。

; 安装位置
WizardSelectDir=选择安装位置
SelectDirDesc=您希望将 [name] 安装到哪里？
SelectDirLabel3=安装程序将把 [name] 安装到以下文件夹。
SelectDirBrowseLabel=单击“下一步”继续。如需选择其他文件夹，请单击“浏览”。
DiskSpaceGBLabel=安装至少需要 [gb] GB 的可用磁盘空间。
DiskSpaceMBLabel=安装至少需要 [mb] MB 的可用磁盘空间。
CannotInstallToNetworkDrive=无法安装到网络驱动器。
CannotInstallToUNCPath=无法安装到 UNC 路径。
InvalidPath=请输入包含驱动器号的完整路径，例如：%n%nC:\APP%n%n或输入以下格式的 UNC 路径：%n%n\\server\share
InvalidDrive=所选驱动器或 UNC 共享不存在或无法访问。请另选位置。
DiskSpaceWarningTitle=磁盘空间不足
DiskSpaceWarning=安装至少需要 %1 KB 的可用空间，但所选驱动器仅剩 %2 KB。%n%n仍要继续吗？
DirNameTooLong=文件夹名称或路径过长。
InvalidDirName=文件夹名称无效。
BadDirName32=文件夹名称不能包含以下字符：%n%n%1
DirExistsTitle=文件夹已存在
DirExists=以下文件夹已存在：%n%n%1%n%n仍要安装到此文件夹吗？
DirDoesntExistTitle=文件夹不存在
DirDoesntExist=以下文件夹不存在：%n%n%1%n%n要创建此文件夹吗？

; 组件、附加任务与快捷方式
WizardSelectComponents=选择组件
SelectComponentsDesc=您希望安装哪些组件？
SelectComponentsLabel2=请勾选要安装的组件，取消勾选不需要的组件，然后单击“下一步”继续。
FullInstallation=完整安装
CompactInstallation=精简安装
CustomInstallation=自定义安装
NoUninstallWarningTitle=组件已安装
NoUninstallWarning=安装程序检测到以下组件已安装：%n%n%1%n%n取消勾选不会卸载这些组件。%n%n仍要继续吗？
ComponentSize1=%1 KB
ComponentSize2=%1 MB
ComponentsDiskSpaceGBLabel=所选组件至少需要 [gb] GB 的磁盘空间。
ComponentsDiskSpaceMBLabel=所选组件至少需要 [mb] MB 的磁盘空间。
WizardSelectTasks=选择附加任务
SelectTasksDesc=您希望执行哪些附加任务？
SelectTasksLabel2=请选择安装 [name] 时要执行的附加任务，然后单击“下一步”。
WizardSelectProgramGroup=选择开始菜单文件夹
SelectStartMenuFolderDesc=您希望将程序快捷方式放在哪里？
SelectStartMenuFolderLabel3=安装程序将在以下开始菜单文件夹中创建程序快捷方式。
SelectStartMenuFolderBrowseLabel=单击“下一步”继续。如需选择其他文件夹，请单击“浏览”。
MustEnterGroupName=请输入文件夹名称。
GroupNameTooLong=文件夹名称或路径过长。
InvalidGroupName=文件夹名称无效。
BadGroupName=文件夹名称不能包含以下字符：%n%n%1
NoProgramGroupCheck2=不创建开始菜单文件夹(&D)

; 确认安装选项
WizardReady=准备安装
ReadyLabel1=现在可以在您的计算机上安装 [name] 了。
ReadyLabel2a=单击“安装”开始安装。如需查看或更改设置，请单击“上一步”。
ReadyLabel2b=单击“安装”开始安装。
ReadyMemoUserInfo=用户信息：
ReadyMemoDir=安装位置：
ReadyMemoType=安装类型：
ReadyMemoComponents=所选组件：
ReadyMemoGroup=开始菜单文件夹：
ReadyMemoTasks=附加任务：

; 下载与解压
DownloadingLabel2=正在下载文件…
ButtonStopDownload=停止下载(&S)
StopDownload=确定要停止下载吗？
ErrorDownloadAborted=下载已中止
ErrorDownloadFailed=下载失败：%1 %2
ErrorDownloadSizeFailed=无法获取文件大小：%1 %2
ErrorProgress=进度无效：当前为 %1，总计 %2
ErrorFileSize=文件大小无效：应为 %1，实际为 %2
ExtractingLabel=正在解压文件…
ButtonStopExtraction=停止解压(&S)
StopExtraction=确定要停止解压吗？
ErrorExtractionAborted=解压已中止
ErrorExtractionFailed=解压失败：%1
ArchiveIncorrectPassword=密码错误
ArchiveIsCorrupted=压缩包已损坏
ArchiveUnsupportedFormat=不支持此压缩格式

; 安装前检查
WizardPreparing=正在准备安装
PreparingDesc=安装程序正在为安装 [name] 做准备。
PreviousInstallNotCompleted=之前有程序尚未完成安装或卸载。请重新启动计算机以完成该操作。%n%n重启后，请重新运行安装程序以完成 [name] 的安装。
CannotContinue=无法继续安装。请单击“取消”退出。
ApplicationsFound=以下应用程序正在使用需要更新的文件。建议允许安装程序自动关闭这些应用程序。
ApplicationsFound2=以下应用程序正在使用需要更新的文件。建议允许安装程序自动关闭这些应用程序。安装完成后，安装程序将尝试重新启动它们。
CloseApplications=自动关闭这些应用程序(&A)
DontCloseApplications=不关闭这些应用程序(&D)
ErrorCloseApplications=安装程序未能自动关闭所有应用程序。建议先手动关闭所有正在使用待更新文件的应用程序，再继续安装。
PrepareToInstallNeedsRestart=安装程序需要重新启动计算机。重启后，请重新运行安装程序以完成 [name] 的安装。%n%n是否立即重启？

; 安装与完成
WizardInstalling=正在安装
InstallingLabel=正在安装 [name]，请稍候。
FinishedHeadingLabel=[name] 安装向导已完成
FinishedLabelNoIcons=[name] 已安装到您的计算机上。
FinishedLabel=[name] 已安装到您的计算机上。您可以通过快捷方式启动程序。
ClickFinish=单击“完成”退出安装程序。
FinishedRestartLabel=需要重新启动计算机才能完成 [name] 的安装。是否立即重启？
FinishedRestartMessage=需要重新启动计算机才能完成 [name] 的安装。%n%n是否立即重启？
ShowReadmeCheck=查看自述文件
YesRadio=是，立即重启计算机(&Y)
NoRadio=否，稍后自行重启(&N)
RunEntryExec=运行 %1
RunEntryShellExec=查看 %1
ChangeDiskTitle=请插入下一张安装盘
SelectDiskLabel2=请插入第 %1 张安装盘，然后单击“确定”。%n%n如果安装文件位于其他文件夹，请输入正确的路径或单击“浏览”。
PathLabel=路径(&P)：
FileNotInDir2=在“%2”中找不到文件“%1”。请插入正确的安装盘或选择其他文件夹。
SelectDirectoryLabel=请指定下一张安装盘的位置。
SetupAborted=安装未完成。%n%n请解决问题后重新运行安装程序。
AbortRetryIgnoreSelectAction=选择操作
AbortRetryIgnoreRetry=重试(&T)
AbortRetryIgnoreIgnore=忽略错误并继续(&I)
AbortRetryIgnoreCancel=取消安装
RetryCancelSelectAction=选择操作
RetryCancelRetry=重试(&T)
RetryCancelCancel=取消

; 安装进度
StatusClosingApplications=正在关闭应用程序…
StatusCreateDirs=正在创建目录…
StatusExtractFiles=正在解压文件…
StatusDownloadFiles=正在下载文件…
StatusCreateIcons=正在创建快捷方式…
StatusCreateIniEntries=正在写入 INI 配置…
StatusCreateRegistryEntries=正在创建注册表项…
StatusRegisterFiles=正在注册文件…
StatusSavingUninstall=正在保存卸载信息…
StatusRunProgram=正在完成安装…
StatusRestartingApplications=正在重新启动应用程序…
StatusRollback=正在撤销更改…

; 系统与配置错误
ErrorInternal2=内部错误：%1
ErrorFunctionFailedNoCode=%1 失败
ErrorFunctionFailed=%1 失败，错误代码为 %2
ErrorFunctionFailedWithMessage=%1 失败，错误代码为 %2。%n%3
ErrorExecutingProgram=无法运行文件：%n%1
ErrorRegOpenKey=打开以下注册表项时出错：%n%1\%2
ErrorRegCreateKey=创建以下注册表项时出错：%n%1\%2
ErrorRegWriteKey=写入以下注册表项时出错：%n%1\%2
ErrorIniEntry=在文件“%1”中创建 INI 配置项时出错。

; 文件校验与冲突处理
FileAbortRetryIgnoreSkipNotRecommended=跳过此文件（不推荐）(&S)
FileAbortRetryIgnoreIgnoreNotRecommended=忽略错误并继续（不推荐）(&I)
SourceIsCorrupted=源文件已损坏
SourceDoesntExist=源文件“%1”不存在
SourceVerificationFailed=源文件验证失败：%1
VerificationSignatureDoesntExist=签名文件“%1”不存在
VerificationSignatureInvalid=签名文件“%1”无效
VerificationKeyNotFound=签名文件“%1”使用了未知密钥
VerificationFileNameIncorrect=文件名不正确
VerificationFileTagIncorrect=文件标签不正确
VerificationFileSizeIncorrect=文件大小不正确
VerificationFileHashIncorrect=文件哈希值不正确
ExistingFileReadOnly2=现有文件为只读，无法替换。
ExistingFileReadOnlyRetry=清除只读属性并重试(&R)
ExistingFileReadOnlyKeepExisting=保留现有文件(&K)
ErrorReadingExistingDest=读取现有文件时出错：
FileExistsSelectAction=选择操作
FileExists2=文件已存在。
FileExistsOverwriteExisting=覆盖现有文件(&O)
FileExistsKeepExisting=保留现有文件(&K)
FileExistsOverwriteOrKeepAll=后续冲突均执行此操作(&D)
ExistingFileNewerSelectAction=选择操作
ExistingFileNewer2=现有文件比即将安装的文件更新。
ExistingFileNewerOverwriteExisting=覆盖现有文件(&O)
ExistingFileNewerKeepExisting=保留现有文件（推荐）(&K)
ExistingFileNewerOverwriteOrKeepAll=后续冲突均执行此操作(&D)
ErrorChangingAttr=更改现有文件属性时出错：
ErrorCreatingTemp=在目标目录中创建文件时出错：
ErrorReadingSource=读取源文件时出错：
ErrorCopying=复制文件时出错：
ErrorDownloading=下载文件时出错：
ErrorExtracting=解压文件时出错：
ErrorReplacingExistingFile=替换现有文件时出错：
ErrorRestartReplace=重启时替换文件失败：
ErrorRenamingTemp=在目标目录中重命名文件时出错：
ErrorRegisterServer=无法注册 DLL/OCX：%1
ErrorRegSvr32Failed=RegSvr32 运行失败，退出代码为 %1
ErrorRegisterTypeLib=无法注册类型库：%1

; 卸载信息与安装后提示
UninstallDisplayNameMark=%1（%2）
UninstallDisplayNameMarks=%1（%2，%3）
UninstallDisplayNameMark32Bit=32 位
UninstallDisplayNameMark64Bit=64 位
UninstallDisplayNameMarkAllUsers=所有用户
UninstallDisplayNameMarkCurrentUser=当前用户
ErrorOpeningReadme=打开自述文件时出错。
ErrorRestartingComputer=安装程序无法重新启动计算机。请手动重启。

; 卸载程序
UninstallNotFound=文件“%1”不存在，无法卸载。
UninstallOpenError=无法打开文件“%1”，无法卸载
UninstallUnsupportedVer=当前版本的卸载程序无法识别卸载日志“%1”的格式，无法卸载
UninstallUnknownEntry=卸载日志中包含未知条目（%1）
ConfirmUninstall=确定要彻底卸载 %1 及其所有组件吗？
UninstallOnlyOnWin64=只能在 64 位 Windows 上卸载此程序。
OnlyAdminCanUninstall=只有具备管理员权限的用户才能卸载此程序。
UninstallStatusLabel=正在从您的计算机中移除 %1，请稍候。
UninstalledAll=已成功从您的计算机中移除 %1。
UninstalledMost=%1 已卸载。%n%n部分内容未能移除，您可以手动删除。
UninstalledAndNeedsRestart=需要重新启动计算机才能完成 %1 的卸载。%n%n是否立即重启？
UninstallDataCorrupted=文件“%1”已损坏，无法卸载
ConfirmDeleteSharedFileTitle=是否删除共享文件？
ConfirmDeleteSharedFile2=系统显示已没有程序使用以下共享文件。是否要删除此文件？%n%n如果仍有程序使用此文件，删除后可能导致这些程序无法正常运行。如不确定，请选择“否”。保留此文件不会影响系统运行。
SharedFileNameLabel=文件名：
SharedFileLocationLabel=位置：
WizardUninstalling=卸载进度
StatusUninstalling=正在卸载 %1…
ShutdownBlockReasonInstallingApp=正在安装 %1。
ShutdownBlockReasonUninstallingApp=正在卸载 %1。

[CustomMessages]
NameAndVersion=%1 版本 %2
AdditionalIcons=其他快捷方式：
CreateDesktopIcon=创建桌面快捷方式(&D)
CreateQuickLaunchIcon=创建快速启动快捷方式(&Q)
ProgramOnTheWeb=%1 官方网站
UninstallProgram=卸载 %1
LaunchProgram=启动 %1
AssocFileExtension=将 %2 文件扩展名与 %1 关联(&A)
AssocingFileExtension=正在将 %2 文件扩展名与 %1 关联…
AutoStartProgramGroupDescription=开机启动：
AutoStartProgram=自动启动 %1
AddonHostProgramNotFound=在所选文件夹中找不到 %1。%n%n仍要继续吗？

TaskDesktopIcon=创建桌面快捷方式
TaskAutoStart=登录 Windows 时自动启动 LandRemote
LaunchAfterInstall=立即启动 LandRemote
InvalidQuotedServicePath=服务路径的引号不匹配。
InvalidServicePath=服务路径无效。
ServiceStateUnknown=无法确认 LandRemoteService 的状态。请在服务启动或停止后重试。
ServiceConfigError=无法读取现有的 LandRemoteService 配置。
ServiceRunningDisabled=LandRemoteService 正在运行，但启动类型为“禁用”。安装程序已保留服务运行，请将启动类型改为“手动”或“自动”后重试。
ActiveSessionBlocked=远程会话或更新正在进行中。请等待会话或更新结束后重试。
SessionGuardError=安装程序无法检查 LandRemote 是否有正在进行的远程会话。请检查状态目录的访问权限后重试。
WorkerNotReady=警告：未能在 15 秒内确认 LandRemote 后台进程已就绪。安装将继续。
ServiceStopError=无法停止 LandRemoteService。
ServiceStopTimeout=LandRemoteService 未能在 45 秒内停止，正在停止的服务最多可再等待 15 秒。
B2InvalidOperation=受监督更新的操作编号无效。请从 LandRemote 重新发起更新。
B2Recovery=无法验证安装或系统服务状态。请管理员离线核对恢复日志后再试。
B2InstallService=安装托管的 LandRemoteService 系统服务并保护本机设备身份
ServiceActionError=执行 LandRemote %1 失败。请检查服务配置后再继续。
ServiceUninstallConfigError=卸载时无法读取 LandRemoteService 的配置。
UninstallAppRunning=检测到 LandRemote 正在运行。请先从系统托盘退出 LandRemote，然后单击“重试”继续卸载，或单击“取消”退出。
UninstallCheckFailed=无法确认 LandRemote 主程序或系统服务进程是否已完全退出。请先关闭 LandRemote 后重试卸载。
UninstallPurgeInstruction=是否同时删除配置文件与配对数据？
UninstallPurgeText=LandRemote 即将完成卸载。您可以保留本机配置与已配对设备以便日后重装使用，也可以立即清理本机共享数据（ProgramData\LandRemote）、应用目录数据以及当前账户（%1）的本地配置与缓存。
UninstallKeepDataTitle=保留配置文件与配对数据（推荐）
UninstallKeepDataNote=保留设备密钥、已配对设备、信令配置与工作台偏好，重新安装后可直接沿用。
UninstallPurgeDataTitle=同时删除配置文件与配对数据
UninstallPurgeDataNote=删除 ProgramData、AppData、LocalAppData 与应用目录内的 LandRemote 数据，重装后需要重新配对。
UninstallPurgeIncomplete=部分配置、缓存或待恢复的系统状态文件未能自动删除（可能被占用、权限受限或仍需等待系统恢复完成）。请稍后手动检查并清理残留的 LandRemote 目录。
