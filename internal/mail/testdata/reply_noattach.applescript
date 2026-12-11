set fieldSep to (character id 31)
set recordSep to (character id 30)
set listSep to (character id 29)
set subSep to (character id 28)
set messageIDText to "42"
set messageIDNum to (messageIDText as integer)
set accountName to "iCloud"
set mailboxName to "INBOX"
set replyText to "Thanks" & linefeed & "bye"

tell application "Mail"
	set msg to missing value
	if accountName is "local" then
		repeat with mb in every mailbox
			try
				if (name of mb as text) is mailboxName then
					set matches to {}
					set cand to «class mssg» id messageIDNum of mb
					if (id of cand) is messageIDNum then set end of matches to cand
					if (count of matches) > 0 then
						set msg to item 1 of matches
						exit repeat
					end if
				end if
			end try
		end repeat
	end if
	if accountName is not "" then
		if exists account accountName then
			set accountList to {account accountName}
		else
			set accountList to {}
		end if
	else
		set accountList to every account
	end if

	repeat with acc in accountList
		if mailboxName is not "" then
			set candidateMailboxes to {}
			try
				set end of candidateMailboxes to (mailbox mailboxName of acc)
			end try
			if (count of candidateMailboxes) is 0 then
				repeat with mb in every mailbox of acc
					try
						if (name of mb as text) is mailboxName then
							set end of candidateMailboxes to mb
							exit repeat
						end if
					end try
				end repeat
			end if
			if (count of candidateMailboxes) is 0 then
				repeat with mb in every mailbox of acc
					try
						set mbName to (name of mb as text)
						ignoring case
							if (mbName contains mailboxName) or (mailboxName contains mbName) then
								set end of candidateMailboxes to mb
								exit repeat
							end if
						end ignoring
					end try
				end repeat
			end if
			repeat with mb in candidateMailboxes
				try
					set matches to {}
					set cand to «class mssg» id messageIDNum of mb
					if (id of cand) is messageIDNum then set end of matches to cand
				on error
					set matches to {}
				end try
				if (count of matches) > 0 then
					set msg to item 1 of matches
					exit repeat
				end if
			end repeat
		else
			try
				set inboxMatches to {}
				set cand to «class mssg» id messageIDNum of inbox of acc
				if (id of cand) is messageIDNum then set end of inboxMatches to cand
			on error
				set inboxMatches to {}
			end try
			if (count of inboxMatches) > 0 then
				set msg to item 1 of inboxMatches
			else
				repeat with mb in every mailbox of acc
					try
						set matches to {}
						set cand to «class mssg» id messageIDNum of mb
						if (id of cand) is messageIDNum then set end of matches to cand
					on error
						set matches to {}
					end try
					if (count of matches) > 0 then
						set msg to item 1 of matches
						exit repeat
					end if
				end repeat
			end if
		end if
		if msg is not missing value then
			exit repeat
		end if
	end repeat
	if msg is missing value then
		error "message_not_found:" & messageIDText
	end if
	set origContent to ""
	try
		set origContent to (content of msg as text)
	end try
	set origSender to ""
	try
		set origSender to (sender of msg as text)
	end try
	set origDate to ""
	try
		set origDate to ((date received of msg) as text)
	end try
	set quotedText to ""
	repeat with p in (paragraphs of origContent)
		set quotedText to quotedText & "> " & (p as text) & linefeed
	end repeat
	set replyMsg to reply msg opening window false reply to all false
	set content of replyMsg to replyText & linefeed & linefeed & origDate & ", " & origSender & ":" & linefeed & quotedText
	save replyMsg
	set toList to address of every to recipient of replyMsg
	set ccList to address of every cc recipient of replyMsg
end tell
set outText to ""
repeat with a in toList
	if outText is not "" then set outText to outText & listSep
	set outText to outText & (a as text)
end repeat
repeat with a in ccList
	if outText is not "" then set outText to outText & listSep
	set outText to outText & (a as text)
end repeat
return outText