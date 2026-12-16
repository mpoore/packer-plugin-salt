## 1.0.0 (December 16th, 2026)
### BREAKING CHANGES:
* The deprecated `staging_directory` option is removed. Use `state_directory` instead.
* The deprecated `env_var_format` option is removed. The environment variable format is now always chosen from the guest OS.
* `target_os` is renamed to `os_type`.
* Templates that still set any of these options will fail validation with an error naming the unsupported option.

### IMPROVEMENTS:
* A `winrm` (or `dockerWindowsContainer`) connection is now treated as Windows without probing the guest.
* The guest OS probe timeout is raised from 10 to 60 seconds, and the PowerShell probe runs with `-NoProfile -NonInteractive`, so a slow first PowerShell start on a freshly installed Windows guest no longer fails the build.
* When OS detection fails, the error now says how each probe failed (timed out, exit status and first line of stderr, or unexpected output).
* `os_type` is validated in `Prepare()`, and must be `linux` or `windows` if used.

### BUGFIXES:
* `target_os` (now `os_type`) was ignored: OS detection always ran and overwrote it, so the workaround suggested by the detection error did not work. Setting `os_type` now skips detection.

## 0.7.1 (December 14th, 2026)
### IMPROVEMENTS:
* Go version updated to 1.26.11 and packer-plugin-sdk updated to v0.6.14
* On Windows, `state_tree` and `pillar_tree` are uploaded as a single zip archive and expanded on the guest, rather than file by file over WinRM. This is much faster and avoids missing or truncated files when the WinRM connection is interrupted.

### BUGFIXES:
* Windows create / remove directory commands passed a PowerShell script block (`-Command {...}`) from cmd.exe, which PowerShell printed instead of running. Directories were therefore never created by the plugin, and `clean` never removed anything.

## 0.7.0 (September 15th, 2026)
### IMPROVEMENTS:
* Go version updated to 1.26.8

## 0.6.0 (July 20th, 2026)
### IMPROVEMENTS:
* The plugin reads and logs the version of salt-call present.
* OS type detection is now more robust and positively identifies both Windows and Linux.

## 0.5.7 (April 16th 2026)
### BUGFIXES:
* OS type detection was occurring after default values were set, affecting Windows builds.

## 0.5.6 (December 18th, 2025)
### IMPROVEMENTS:
* Added the optional setting of `log_level`, which is used to control console messages from salt-call.

## 0.5.5 (October 29th, 2025)
### IMPROVEMENTS:
* The default OS remains "linux", but the provisioner now detects "windows" automatically.
* The target_os option is to be deprecated in a future release.
* Go version updated to 1.25

# 0.5.1 (October 1st, 2025)
### BUGFIXES:
* Windows environment variables are formatted correctly
* Hardcoded linux command removed from create directory function (naughty developer)
* Hardcoded linux command removed from delete directory function (ooops)

## 0.5.0 (August 29th, 2025)
### IMPROVEMENTS:
* Salt pillar files and file trees are now supported.
* The staging_directory option is to be deprecated in favour of a renamed state_directory option.
* The env_var_format option is to be deprecated.

## 0.1.2 (June 19th, 2024)
### IMPROVEMENTS:
* Documentation completed

## 0.1.1 (June 18, 2024)
* First working release