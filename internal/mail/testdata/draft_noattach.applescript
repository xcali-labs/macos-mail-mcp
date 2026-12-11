set fieldSep to (character id 31)
set recordSep to (character id 30)
set listSep to (character id 29)
set subSep to (character id 28)
set subjectText to "Hi \"there\""
set contentText to "line1" & linefeed & "line2"

tell application "Mail"
	if not (exists account "iCloud") then
		error "account_not_found:" & "iCloud"
	end if
	set senderAddress to item 1 of (get email addresses of account "iCloud")

	set newMessage to make new outgoing message with properties {visible:false, subject:subjectText, content:contentText, sender:senderAddress}
	tell newMessage

		set a0 to "a@example.com"
		make new to recipient at end of to recipients with properties {address:a0}

		set a0 to "b@example.com"
		make new cc recipient at end of cc recipients with properties {address:a0}
	end tell
	save newMessage
	return (id of newMessage as text)
end tell