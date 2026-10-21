#!/usr/bin/env python3
"""Inbox OTP query for the otpfeed watcher (runs ON blackwall).

Usage: otp-query.py <recipient> <since-iso-utc>
Prints tab-separated subject/body rows, ONE RECORD PER LINE: tabs,
newlines and CRs are stripped from both fields. The Go watcher splits
output by line, so multi-line bodies would otherwise break parsing
(verified 2026-10-21: HTML body newlines hid the code from extractCode).

Deploy: scp automation/internal/otpfeed/otp-query.py blackwall-direct:/home/scriptkid/bin/otp-query.py
Read-only sqlite; no writes, no secrets in output besides the mail itself.
"""
import sqlite3
import sys


def clean(s):
    return (s or '').replace('\t', ' ').replace('\r', ' ').replace('\n', ' ')


db = sqlite3.connect('/home/scriptkid/.autoApiKeys/autokey.db')
for r in db.execute(
    "SELECT subject,body_text FROM inbound_emails "
    "WHERE recipient=? AND received_at>? ORDER BY received_at DESC LIMIT 5",
    (sys.argv[1], sys.argv[2]),
):
    print(clean(r[0]) + '\t' + clean(r[1]))
