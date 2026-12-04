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
	set wasRunning to running of application id "com.apple.Terminal"
	tell application id "com.apple.Terminal"
		activate
		if not wasRunning then
			repeat 30 times
				if (count of windows) > 0 then exit repeat
				delay 0.1
			end repeat
		end if
		if not wasRunning and (count of windows) > 0 then
			do script theCommand in window 1
		else
			do script theCommand
		end if
	end tell
end open location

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
	return "'/Users/me/My \"Tools\"/it'\\''s/bits' deep-link -- " & quoted form of theURL
end commandFor
