Set WshShell = CreateObject("WScript.Shell")
WshShell.CurrentDirectory = "H:\workbuddy2api"
WshShell.Run "H:\workbuddy2api\workbuddy2api.exe -config config.json", 0, False
