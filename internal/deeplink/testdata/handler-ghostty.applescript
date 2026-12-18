on open location theURL
	try
		set theCommand to commandFor(theURL)
	on error
		activate
		display alert "Bits CLI" message "That link isn't a valid Bits CLI link." as warning giving up after 10
		return
	end try
	if not bitsInstalled() then
		activate
		display alert "Bits CLI" message "Bits CLI isn't installed anymore." as warning giving up after 10
		return
	end if
	set theTerminalCommand to "'/Users/me/My \"Tools\"/it'\\''s/bits' deep-link -- " & quoted form of theURL
	if installed("com.mitchellh.ghostty") then
		set wasRunning to running of application id "com.mitchellh.ghostty"
		try
			tell application id "com.mitchellh.ghostty" to count windows
		on error number errNum
			if errNum is not in {-1743, -1712, -600, -609} then return
			delay 1
			try
				tell application id "com.mitchellh.ghostty" to count windows
			on error number errNum
				if errNum is -1743 then
					activate
					display alert "Bits CLI" message "Allow Bits CLI URL Handler to control Ghostty in System Settings → Privacy & Security → Automation." as warning giving up after 10
				end if
				return
			end try
		end try
		try
			tell application id "com.mitchellh.ghostty"
				activate
				set theTerminal to missing value
				if not wasRunning then
					repeat 30 times
						try
							if (count of windows) = 1 then
								if (count of tabs of window 1) = 1 then
									if (count of terminals of tab 1 of window 1) = 1 then
										set thePid to pid of terminal 1 of tab 1 of window 1
										tell current application to set procName to do shell script "/bin/ps -o comm= -p " & thePid
										if my isShell(procName) then set theTerminal to terminal 1 of tab 1 of window 1
									end if
								end if
							end if
						end try
						if theTerminal is not missing value then exit repeat
						delay 0.1
					end repeat
				end if
				if theTerminal is missing value then
					set theConfig to new surface configuration
					set initial input of theConfig to theTerminalCommand & return
					new window with configuration theConfig
				else
					repeat 30 times
						try
							if (perform action ("text:" & theCommand & "\\r") on theTerminal) then exit repeat
						end try
						delay 0.1
					end repeat
				end if
			end tell
		on error errMsg
			if errMsg contains "macos-applescript" then openInTerminal(theTerminalCommand)
		end try
	else
		openInTerminal(theTerminalCommand)
	end if
end open location

on idleShell(procs)
	set logins to 0
	set shells to 0
	repeat with proc in procs
		set procName to contents of proc
		if procName is "login" then
			set logins to logins + 1
		else
			if procName starts with "-" and (length of procName) > 1 then set procName to text 2 thru -1 of procName
			if procName is not in {"sh", "bash", "zsh", "fish", "dash", "ksh"} then return false
			set shells to shells + 1
		end if
	end repeat
	return logins = 1 and shells = 1
end idleShell

on bitsInstalled()
	set bitsPath to "/Users/me/My \"Tools\"/it's/bits"
	try
		(POSIX file bitsPath) as alias
		return true
	on error
		return false
	end try
end bitsInstalled

on commandFor(theURL)
	if not (theURL starts with "datadog-bits-cli://") then error "not a Bits CLI link"
	set codePoints to id of theURL
	repeat with i from 1 to count of codePoints
		if (item i of codePoints) is not in {65, 66, 67, 68, 69, 70, 71, 72, 73, 74, 75, 76, 77, 78, 79, 80, 81, 82, 83, 84, 85, 86, 87, 88, 89, 90, 97, 98, 99, 100, 101, 102, 103, 104, 105, 106, 107, 108, 109, 110, 111, 112, 113, 114, 115, 116, 117, 118, 119, 120, 121, 122, 48, 49, 50, 51, 52, 53, 54, 55, 56, 57, 45, 46, 95, 126, 37, 43, 38, 61, 63, 47, 58} then error "unexpected character"
	end repeat
	return "'/Users/me/My \"Tools\"/it'\\\\''s/bits' deep-link -- " & quoted form of theURL
end commandFor

on openInTerminal(theCommand)
	set wasRunning to running of application id "com.apple.Terminal"
	try
		tell application id "com.apple.Terminal" to count windows
	on error number errNum
		if errNum is not in {-1743, -1712, -600, -609} then return
		delay 1
		try
			tell application id "com.apple.Terminal" to count windows
		on error number errNum
			if errNum is -1743 then
				activate
				display alert "Bits CLI" message "Allow Bits CLI URL Handler to control Terminal in System Settings → Privacy & Security → Automation." as warning giving up after 10
			end if
			return
		end try
	end try
	tell application id "com.apple.Terminal"
		activate
		set reuse to false
		if not wasRunning then
			repeat 30 times
				try
					if (count of windows) = 1 then
						if (count of tabs of window 1) = 1 then
							if not (busy of tab 1 of window 1) then
								set reuse to my idleShell(processes of tab 1 of window 1)
							end if
						end if
					end if
				end try
				if reuse then exit repeat
				delay 0.1
			end repeat
		end if
		if reuse then
			do script theCommand in window 1
		else
			do script theCommand
		end if
	end tell
end openInTerminal

on isShell(procName)
	if procName starts with "-" and (length of procName) > 1 then set procName to text 2 thru -1 of procName
	if procName contains "/" then
		set AppleScript's text item delimiters to "/"
		set procName to last text item of procName
		set AppleScript's text item delimiters to ""
	end if
	return procName is in {"sh", "bash", "zsh", "fish", "dash", "ksh"}
end isShell

on installed(bundleID)
	try
		name of application id bundleID
		return true
	on error
		return false
	end try
end installed
