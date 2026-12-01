$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Console]::InputEncoding = [Text.UTF8Encoding]::new($false)
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)

function Reply($Status, $Data) {
    [Console]::WriteLine((@{ status = $Status; data = $Data } | ConvertTo-Json -Depth 8 -Compress))
}

$submissionAttempted = $false
try {
    $request = [Console]::In.ReadToEnd() | ConvertFrom-Json
    if ($request.sessionId -cnotmatch '^local_[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$') {
        Reply 'session_not_open'
        exit
    }
    Add-Type -AssemblyName UIAutomationClient, UIAutomationTypes
    Add-Type @'
using System;
using System.Linq;
using System.Collections.Generic;
using System.Diagnostics;
using System.Runtime.InteropServices;

public static class RunWeftClaudeDesktop {
    private delegate bool WindowCallback(IntPtr window, IntPtr data);
    [DllImport("user32.dll")] private static extern bool EnumWindows(WindowCallback callback, IntPtr data);
    [DllImport("user32.dll")] private static extern uint GetWindowThreadProcessId(IntPtr window, out int process);
    [DllImport("user32.dll")] public static extern IntPtr GetForegroundWindow();
    [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr window);
    [DllImport("user32.dll")] public static extern bool ShowWindowAsync(IntPtr window, int command);
    [DllImport("user32.dll")] public static extern IntPtr SetThreadDpiAwarenessContext(IntPtr context);
    [DllImport("user32.dll")] private static extern bool SetCursorPos(int x, int y);
    [DllImport("user32.dll")] private static extern IntPtr WindowFromPoint(Point point);
    [DllImport("user32.dll")] private static extern IntPtr GetAncestor(IntPtr window, uint flags);
    [DllImport("user32.dll")] private static extern uint SendInput(uint count, Input[] input, int size);

    [StructLayout(LayoutKind.Sequential)]
    private struct Point { public int x, y; }
    // The native INPUT union is sized by MOUSEINPUT, which is its largest member.
    [StructLayout(LayoutKind.Sequential)]
    private struct MouseInput { public int x, y; public uint data, flags, time; public IntPtr extra; }
    [StructLayout(LayoutKind.Sequential)]
    private struct Key { public ushort vk, scan; public uint flags, time; public IntPtr extra; }
    [StructLayout(LayoutKind.Explicit)]
    private struct InputValue { [FieldOffset(0)] public MouseInput mouse; [FieldOffset(0)] public Key key; }
    [StructLayout(LayoutKind.Sequential)]
    private struct Input { public uint type; public InputValue value; }

    public static IntPtr[] Windows() {
        var ids = new HashSet<int>();
        foreach (var process in Process.GetProcessesByName("Claude")) {
            try {
                string path = process.MainModule.FileName;
                if (path.EndsWith(@"\app\Claude.exe", StringComparison.OrdinalIgnoreCase)
                    && (path.IndexOf(@"\WindowsApps\Claude_", StringComparison.OrdinalIgnoreCase) >= 0
                        || path.IndexOf(@"\AnthropicClaude\", StringComparison.OrdinalIgnoreCase) >= 0)) {
                    ids.Add(process.Id);
                }
            } catch (System.ComponentModel.Win32Exception) { }
            catch (InvalidOperationException) { }
            finally { process.Dispose(); }
        }
        var windows = new List<IntPtr>();
        EnumWindows((window, data) => {
            int process;
            GetWindowThreadProcessId(window, out process);
            if (ids.Contains(process)) windows.Add(window);
            return true;
        }, IntPtr.Zero);
        return windows.ToArray();
    }

    private static Input Keyboard(ushort vk, ushort scan, uint flags) {
        return new Input { type = 1, value = new InputValue { key = new Key { vk = vk, scan = scan, flags = flags } } };
    }

    public static bool OwnsForeground(IntPtr window) {
        int target;
        int foreground;
        GetWindowThreadProcessId(window, out target);
        GetWindowThreadProcessId(GetForegroundWindow(), out foreground);
        return target != 0 && foreground == target;
    }

    public static bool Click(IntPtr window, int x, int y) {
        var point = new Point { x = x, y = y };
        if (GetAncestor(WindowFromPoint(point), 2) != window || !SetCursorPos(x, y)
            || GetAncestor(WindowFromPoint(point), 2) != window) return false;
        var down = new Input { value = new InputValue { mouse = new MouseInput { flags = 2 } } };
        var up = new Input { value = new InputValue { mouse = new MouseInput { flags = 4 } } };
        return SendInput(2, new Input[] { down, up }, Marshal.SizeOf(typeof(Input))) == 2;
    }

    public static bool TypeText(IntPtr window, string text) {
        var keys = new List<Input>(text.Length * 2);
        foreach (char ch in text) {
            if (ch == '\n') {
                // Shift+Enter inserts a paragraph in ProseMirror.
                keys.Add(Keyboard(0x10, 0, 0));
                keys.Add(Keyboard(0x0d, 0, 0));
                keys.Add(Keyboard(0x0d, 0, 2));
                keys.Add(Keyboard(0x10, 0, 2));
            } else {
                keys.Add(Keyboard(0, ch, 4));
                keys.Add(Keyboard(0, ch, 6));
            }
        }
        return OwnsForeground(window) &&
            SendInput((uint)keys.Count, keys.ToArray(), Marshal.SizeOf(typeof(Input))) == keys.Count;
    }
}
'@

    [void][RunWeftClaudeDesktop]::SetThreadDpiAwarenessContext([IntPtr](-4))
    $descendants = [Windows.Automation.TreeScope]::Descendants
    $documentCondition = [Windows.Automation.PropertyCondition]::new(
        [Windows.Automation.AutomationElement]::ControlTypeProperty, [Windows.Automation.ControlType]::Document)
    $valuePattern = [Windows.Automation.ValuePattern]::Pattern
    $textPattern = [Windows.Automation.TextPattern]::Pattern
    $expectedUrl = 'app://localhost/epitaxy/' + $request.sessionId
    $matches = @(
        foreach ($handle in [RunWeftClaudeDesktop]::Windows()) {
            try {
                $root = [Windows.Automation.AutomationElement]::FromHandle($handle)
                foreach ($doc in $root.FindAll($descendants, $documentCondition)) {
                    $value = $null
                    if ($doc.TryGetCurrentPattern($valuePattern, [ref]$value) -and
                        $value.Current.Value -ceq $expectedUrl) {
                        @{ Window = $handle; Document = $doc }
                    }
                }
            } catch [Windows.Automation.ElementNotAvailableException] {}
        }
    )
    if ($matches.Count -ne 1) { Reply 'session_not_open'; exit }
    $target = $matches[0]

    function FindControls($Name, $Type) {
        $named = [Windows.Automation.PropertyCondition]::new(
            [Windows.Automation.AutomationElement]::NameProperty, $Name)
        $typed = [Windows.Automation.PropertyCondition]::new(
            [Windows.Automation.AutomationElement]::ControlTypeProperty, $Type)
        $condition = [Windows.Automation.AndCondition]::new($named, $typed)
        foreach ($element in $target.Document.FindAll($descendants, $condition)) { $element }
    }

    function IsTarget() {
        return $target.Document.GetCurrentPattern($valuePattern).Current.Value -ceq $expectedUrl
    }

    function GetApprovalCard() {
        if (!(IsTarget)) { throw 'session_not_open' }
        $group = [Windows.Automation.PropertyCondition]::new(
            [Windows.Automation.AutomationElement]::ControlTypeProperty, [Windows.Automation.ControlType]::Group)
        $cards = @($target.Document.FindAll($descendants, $group) | Where-Object {
            $_.Current.ClassName -match '(^|\s)epitaxy-approval-card(\s|$)' -and
            $_.Current.Name -cmatch '^Permission request: [A-Za-z0-9_-]+$' -and !$_.Current.IsOffscreen
        })
        if ($cards.Count -ne 1) { return }
        $card = $cards[0]
        $parent = [Windows.Automation.TreeWalker]::ControlViewWalker.GetParent($card)
        if (!$parent -or $parent.Current.Name -cne 'Primary pane') { return }
        $button = [Windows.Automation.PropertyCondition]::new(
            [Windows.Automation.AutomationElement]::ControlTypeProperty, [Windows.Automation.ControlType]::Button)
        $buttons = @($card.FindAll($descendants, $button) | Where-Object { $_.Current.IsEnabled -and !$_.Current.IsOffscreen })
        $allow = @($buttons | Where-Object { $_.Current.Name -cmatch '^Allow once( [1-9])?( Ctrl\+Enter)?$' })
        $deny = @($buttons | Where-Object { $_.Current.Name -cmatch '^Deny( [1-9])?$' })
        $question = @($buttons | Where-Object { $_.Current.Name -cmatch '^Allow Claude to .+\?$' })
        if ($allow.Count -ne 1 -or $deny.Count -ne 1 -or $question.Count -ne 1) { return }
        $kind = $card.Current.Name.Substring('Permission request: '.Length)
        $title = $question[0].Current.Name
        $text = [Windows.Automation.PropertyCondition]::new(
            [Windows.Automation.AutomationElement]::ControlTypeProperty, [Windows.Automation.ControlType]::Text)
        $details = @($card.FindAll($descendants, $text) | ForEach-Object {$_.Current.Name} |
            Where-Object {$_.Length -gt 0} | Select-Object -Unique) -join [Environment]::NewLine
        if (!$details -or $details.Length -gt 8192 -or $title.Length -gt 512) { return }
        $identity = @($expectedUrl, ($card.GetRuntimeId() -join ','),
                      ($allow[0].GetRuntimeId() -join ','), ($deny[0].GetRuntimeId() -join ','),
                      $kind, $title, $details) | ConvertTo-Json -Compress
        $sha = [Security.Cryptography.SHA256]::Create()
        try { $key = [BitConverter]::ToString($sha.ComputeHash([Text.Encoding]::UTF8.GetBytes($identity))).Replace('-', '').ToLowerInvariant() }
        finally { $sha.Dispose() }
        return @{
            Payload = @{ key = $key; kind = $kind; title = $title; details = $details }
            Approve = $allow[0]
            Reject = $deny[0]
        }
    }

    if ($request.operation -in @('approval', 'respond_approval')) {
        $card = GetApprovalCard
        if ($request.operation -eq 'approval') {
            Reply 'approval' $(if ($card) { $card.Payload })
            exit
        }
        if (!$card -or $request.key -cne $card.Payload.key -or $request.action -cnotin @('approve', 'reject') -or !(IsTarget)) {
            Reply 'approval_stale'
            exit
        }
        $targetButton = if ($request.action -ceq 'approve') { $card.Approve } else { $card.Reject }
        $invoke = $targetButton.GetCurrentPattern([Windows.Automation.InvokePattern]::Pattern)
        $transcript = Get-Item -LiteralPath $request.transcript -ErrorAction SilentlyContinue
        if (!$transcript -or $transcript.PSIsContainer -or $transcript.Length -ne $request.length -or
            [string]$transcript.LastWriteTimeUtc.Ticks -cne $request.writeTicks -or !(IsTarget)) {
            Reply 'approval_stale'
            exit
        }
        $submissionAttempted = $true
        $invoke.Invoke()
        for ($read = 0; $read -lt 12; $read++) {
            Start-Sleep -Milliseconds 85
            if (!(IsTarget)) { break }
            $current = GetApprovalCard
            if (!$current -or $current.Payload.key -cne $request.key) {
                Reply 'approval_submitted'
                exit
            }
        }
        Reply 'submission_unknown'
        exit
    }

    function GetSettingTrigger($Kind) {
        $panes = @(FindControls 'Primary pane' ([Windows.Automation.ControlType]::Group))
        if ($panes.Count -ne 1) { return }
        $walker = [Windows.Automation.TreeWalker]::ControlViewWalker
        $condition = [Windows.Automation.PropertyCondition]::new(
            [Windows.Automation.AutomationElement]::ControlTypeProperty, [Windows.Automation.ControlType]::Button)
        $pickers = @(foreach ($item in $panes[0].FindAll($descendants, $condition)) {
            $parent = $walker.GetParent($item)
            $pattern = $null
            if ($parent -and [Windows.Automation.Automation]::Compare($parent, $panes[0]) -and
                $item.Current.ClassName -like 'group/dd *' -and
                $item.TryGetCurrentPattern([Windows.Automation.ExpandCollapsePattern]::Pattern, [ref]$pattern)) { $item }
        })
        $permissionNames = @('Ask permissions', 'Accept edits', 'Plan mode', 'Bypass permissions', 'Auto mode', "Don't ask")
        if ($Kind -eq 'permission') {
            $pickers | Where-Object { $_.Current.Name -cin $permissionNames }
        } elseif ($Kind -eq 'effort') {
            $pickers | Where-Object { $_.Current.Name -clike 'Effort: *' }
        } elseif ($Kind -eq 'model') {
            $pickers | Where-Object {
                $_.Current.Name -cnotin ($permissionNames + @('Add')) -and $_.Current.Name -cnotlike 'Effort: *'
            }
        }
    }

    function WithSettingMenu($Kind, $Apply, $Value) {
        if (!(IsTarget)) { throw 'session_not_open' }
        $triggers = @(GetSettingTrigger $Kind)
        if ($triggers.Count -ne 1 -or !$triggers[0].Current.IsEnabled) { throw 'setting_unavailable' }
        $triggerName = $triggers[0].Current.Name
        $expanded = $triggers[0].GetCurrentPattern([Windows.Automation.ExpandCollapsePattern]::Pattern)
        if ($expanded.Current.ExpandCollapseState -ne 'Collapsed') { throw 'setting_menu_in_use' }
        try {
            $expanded.Expand()
            $controlType = if ($Kind -eq 'effort') { [Windows.Automation.ControlType]::Slider } else { [Windows.Automation.ControlType]::Menu }
            $controlName = if ($Kind -eq 'effort') { 'Effort' } else { $triggerName }
            $menus = @()
            for ($wait = 0; $wait -lt 9; $wait++) {
                $menus = @(FindControls $controlName $controlType)
                if ($menus.Count -eq 1) { break }
                Start-Sleep -Milliseconds 75
            }
            if ($menus.Count -ne 1 -or !(IsTarget)) { throw 'setting_unavailable' }
            if ($Kind -eq 'effort') {
                $range = $menus[0].GetCurrentPattern([Windows.Automation.RangeValuePattern]::Pattern)
                $labels = @('Low', 'Medium', 'High', 'Extra', 'Max')
                $current = $menus[0].GetCurrentPattern($valuePattern).Current.Value
                $index = [int]$range.Current.Value
                if ($range.Current.IsReadOnly -or $range.Current.Minimum -ne 0 -or $range.Current.SmallChange -ne 1 -or
                    $index -lt 0 -or $index -ge $labels.Length -or $labels[$index] -cne $current) { throw 'setting_unavailable' }
                if (!$Apply) { return @{ value = $index; max = [Math]::Min($range.Current.Maximum, 4) } }
                if ($Value -notin (0..[Math]::Min($range.Current.Maximum, 4))) { throw 'setting_unavailable' }
                if ($index -ne $Value -and (IsTarget)) { $range.SetValue([double]$Value) }
                return
            }

            $groupName = if ($Kind -eq 'model') { 'Models' } else { 'Mode' }
            $groupCondition = [Windows.Automation.AndCondition]::new(
                [Windows.Automation.PropertyCondition]::new([Windows.Automation.AutomationElement]::NameProperty, $groupName),
                [Windows.Automation.PropertyCondition]::new([Windows.Automation.AutomationElement]::ControlTypeProperty, [Windows.Automation.ControlType]::Group))
            $group = $menus[0].FindFirst($descendants, $groupCondition)
            if ($null -eq $group) { throw 'setting_unavailable' }
            $optionCondition = [Windows.Automation.PropertyCondition]::new(
                [Windows.Automation.AutomationElement]::ControlTypeProperty, [Windows.Automation.ControlType]::RadioButton)
            $options = @($group.FindAll($descendants, $optionCondition) | Where-Object {$_.Current.IsEnabled})
            if (!$Apply) {
                foreach ($item in $options) {
                    $selection = $item.GetCurrentPattern([Windows.Automation.SelectionItemPattern]::Pattern)
                    @{ name = $item.Current.Name; selected = $selection.Current.IsSelected }
                }
                return
            }
            $choice = @($options | Where-Object {$_.Current.Name -ceq $Value})
            if ($choice.Count -ne 1 -or !(IsTarget)) { throw 'setting_choice_changed' }
            $selected = $choice[0].GetCurrentPattern([Windows.Automation.SelectionItemPattern]::Pattern)
            if (!$selected.Current.IsSelected) {
                $choice[0].GetCurrentPattern([Windows.Automation.InvokePattern]::Pattern).Invoke()
                # Let the native click finish before closing or re-reading its menu.
                for ($wait = 0; $wait -lt 10; $wait++) {
                    Start-Sleep -Milliseconds 75
                    try {
                        if ($expanded.Current.ExpandCollapseState -eq 'Collapsed') { break }
                    } catch [Windows.Automation.ElementNotAvailableException] { break }
                }
            }
        } finally {
            try { if ($expanded.Current.ExpandCollapseState -eq 'Expanded') { $expanded.Collapse() } } catch {}
        }
    }

    if ($request.operation -in @('settings', 'select_setting')) {
        try {
            if ($request.operation -eq 'settings' -and $request.kind -eq 'all') {
                $data = @{}
                foreach ($kind in @('model', 'permission', 'effort')) {
                    try { $data[$kind] = @(WithSettingMenu $kind $false $null) }
                    catch { $data[$kind] = @() }
                }
                Reply 'settings' $data
                exit
            }
            if ($request.kind -notin @('model', 'permission', 'effort')) { throw 'setting_unavailable' }
            if ($request.operation -eq 'select_setting') {
                if ($request.kind -eq 'effort' -and $request.expectedModel) {
                    $selectedModels = @(WithSettingMenu 'model' $false $null | Where-Object {$_.selected})
                    if ($selectedModels.Count -ne 1 -or $selectedModels[0].name -cne $request.expectedModel) {
                        throw 'setting_choice_changed'
                    }
                }
                WithSettingMenu $request.kind $true $request.value
                for ($read = 0; $read -lt 5; $read++) {
                    Start-Sleep -Milliseconds 180
                    try {
                        $data = @(WithSettingMenu $request.kind $false $null)
                        if ($request.kind -eq 'effort') {
                            if ($data.Count -eq 1 -and $data[0].value -eq $request.value) {
                                Reply 'settings' $data
                                exit
                            }
                        } elseif (@($data | Where-Object { $_.selected -and $_.name -ceq $request.value }).Count -eq 1) {
                            Reply 'settings' $data
                            exit
                        }
                    } catch {
                        if (!(IsTarget)) { throw 'session_not_open' }
                    }
                }
                throw 'setting_unavailable'
            }
            Reply 'settings' @(WithSettingMenu $request.kind $false $null)
        } catch {
            $code = $_.Exception.Message
            if ($code -notin @('session_not_open', 'setting_unavailable', 'setting_menu_in_use', 'setting_choice_changed')) {
                $code = 'setting_unavailable'
            }
            Reply $code
        }
        exit
    }

    $editors = @(FindControls 'Prompt' ([Windows.Automation.ControlType]::Group))
    $buttons = @(FindControls 'Send' ([Windows.Automation.ControlType]::Button))
    if ($editors.Count -ne 1 -or $buttons.Count -ne 1) { Reply 'composer_unavailable'; exit }
    $editor = $editors[0]
    $button = $buttons[0]
    if ($request.operation -eq 'probe') { Reply 'ready'; exit }
    if ($request.operation -ne 'send') { Reply 'composer_unavailable'; exit }

    function ReadPrompt() {
        $currentEditors = @(FindControls 'Prompt' ([Windows.Automation.ControlType]::Group))
        if ($currentEditors.Count -ne 1) { return $null }
        return $currentEditors[0].GetCurrentPattern($textPattern).DocumentRange.GetText(-1).Replace("`r", '').Trim()
    }
    function IsEmpty() {
        $current = ReadPrompt
        return !$button.Current.IsEnabled -and ($current -ceq '' -or $current -ceq 'Type / for commands')
    }
    function ClickControl($Control) {
        $point = [System.Windows.Point]::new(0, 0)
        return $Control.TryGetClickablePoint([ref]$point) -and
            [RunWeftClaudeDesktop]::Click($target.Window, [int]$point.X, [int]$point.Y)
    }

    if (!(IsEmpty)) { Reply 'draft_or_busy'; exit }
    if ([RunWeftClaudeDesktop]::GetForegroundWindow() -ne $target.Window) {
        [void][RunWeftClaudeDesktop]::ShowWindowAsync($target.Window, 9)
        [void][RunWeftClaudeDesktop]::SetForegroundWindow($target.Window)
    }
    $clicked = $false
    for ($wait = 0; $wait -lt 8; $wait++) {
        if (!(IsTarget) -or !(IsEmpty)) { Reply 'draft_or_busy'; exit }
        if (ClickControl $editor) { $clicked = $true; break }
        Start-Sleep -Milliseconds 125
    }
    if (!$clicked) { Reply 'focus_required'; exit }
    for ($wait = 0; $wait -lt 12; $wait++) {
        $hasFocus = [RunWeftClaudeDesktop]::OwnsForeground($target.Window) -and
            [Windows.Automation.Automation]::Compare($editor, [Windows.Automation.AutomationElement]::FocusedElement)
        if ($hasFocus) { break }
        Start-Sleep -Milliseconds 125
        if ($wait -in @(2, 6) -and (IsTarget) -and (IsEmpty)) {
            [void](ClickControl $editor)
        }
    }
    if (!$hasFocus -or !(IsTarget) -or !(IsEmpty)) {
        Reply 'focus_required'
        exit
    }
    $content = $request.content.Replace("`r`n", "`n").Replace("`r", "`n").Trim()
    if (!$content -or ![RunWeftClaudeDesktop]::TypeText($target.Window, $content)) {
        Reply 'input_not_inserted'
        exit
    }
    Start-Sleep -Milliseconds 350
    for ($read = 0; $read -lt 60; $read++) {
        if (!(IsTarget)) { Reply 'draft_changed'; exit }
        if ((ReadPrompt) -ceq $content) {
            $buttons = @(FindControls 'Send' ([Windows.Automation.ControlType]::Button))
            if ($buttons.Count -ne 1 -or !$buttons[0].Current.IsEnabled) {
                Start-Sleep -Milliseconds 75
                continue
            }
            if (!(IsTarget) -or (ReadPrompt) -cne $content) { Reply 'draft_changed'; exit }
            $submit = $buttons[0].GetCurrentPattern([Windows.Automation.InvokePattern]::Pattern)
            $submissionAttempted = $true
            $submit.Invoke()
            Reply 'submitted'
            exit
        }
        Start-Sleep -Milliseconds 75
    }
    Reply 'draft_changed'
} catch {
    if ($submissionAttempted) { Reply 'submission_unknown' }
    else { Reply 'composer_unavailable' }
}
