// Admin UI Enhancements
document.addEventListener('DOMContentLoaded', function() {
    const dismissPrefix = 'guestbooks.dismissedCallout.';
    document.querySelectorAll('[data-dismissible-callout]').forEach(callout => {
        const key = callout.getAttribute('data-dismissible-callout');
        if (!key) return;
        try {
            if (window.localStorage.getItem(dismissPrefix + key) === '1') {
                callout.hidden = true;
                callout.style.display = 'none';
            }
        } catch (e) {}
        const btn = callout.querySelector('.callout-dismiss');
        if (btn) {
            btn.addEventListener('click', () => {
                callout.hidden = true;
                callout.style.display = 'none';
                try {
                    window.localStorage.setItem(dismissPrefix + key, '1');
                } catch (e) {}
            });
        }
    });

    const csrfToken = document.querySelector('meta[name="csrf-token"]')?.content || '';
    async function confirmMutation(response, expectedText) {
        if (response.status === 401 || response.redirected) {
            throw new Error('Your session has expired. Sign in again before retrying; displayed messages have not been changed.');
        }
        if (response.status === 403) {
            throw new Error('This form has expired. Reload the page and sign in if needed before retrying.');
        }
        const type = (response.headers.get('Content-Type') || '').split(';')[0].trim().toLowerCase();
        if (!response.ok) {
            if (response.status === 400 && type === 'text/plain') {
                const detail = (await response.text()).trim();
                if (detail) throw new Error(detail);
            }
            throw new Error('The operation failed. Your selection has been preserved; please try again.');
        }
        if (type === 'text/plain') {
            if ((await response.text()).trim() === expectedText) return;
        } else if (type === 'application/json') {
            const result = await response.json();
            if (result && result.success === true) return;
        }
        throw new Error('Unexpected server response. No local changes were made; sign in again or reload before retrying.');
    }
    
    // Bulk message actions functionality
    const messagesContainer = document.getElementById('messages-container');
    if (messagesContainer) {
        const selectAllCheckbox = document.getElementById('select-all-messages');
        const messageCheckboxes = () => messagesContainer.querySelectorAll('.message-checkbox');
        const bulkActions = document.getElementById('bulk-actions');
        const selectedCountSpan = document.getElementById('selected-count');
        const bulkApproveBtn = document.getElementById('bulk-approve-btn');
        const bulkSpamBtn = document.getElementById('bulk-spam-btn');
        const bulkDeleteBtn = document.getElementById('bulk-delete-btn');
        const setBulkButtonsDisabled = (disabled) => {
            if (bulkApproveBtn) bulkApproveBtn.disabled = disabled;
            if (bulkSpamBtn) bulkSpamBtn.disabled = disabled;
            if (bulkDeleteBtn) bulkDeleteBtn.disabled = disabled;
        };
        
        // Track selected message IDs
        let selectedMessageIds = new Set();
        
        // Update UI based on selection
        function updateBulkActionsUI() {
            selectedMessageIds = new Set(Array.from(messageCheckboxes()).filter(checkbox => checkbox.checked).map(checkbox => checkbox.dataset.messageId));
            const count = selectedMessageIds.size;
            if (count > 0) {
                bulkActions.style.display = 'block';
                selectedCountSpan.textContent = `${count} message${count !== 1 ? 's' : ''} selected`;
            } else {
                bulkActions.style.display = 'none';
            }
            
            // Update select all checkbox state
            if (selectAllCheckbox) {
                selectAllCheckbox.checked = count === messageCheckboxes().length && count > 0;
                selectAllCheckbox.indeterminate = count > 0 && count < messageCheckboxes().length;
            }
        }
        
        // Handle individual checkbox change
        messageCheckboxes().forEach(checkbox => {
            checkbox.addEventListener('change', function() {
                const messageId = this.getAttribute('data-message-id');
                const messageCard = this.closest('.message-row');
                
                if (this.checked) {
                    selectedMessageIds.add(messageId);
                    messageCard.style.background = 'var(--primary-light)';
                } else {
                    selectedMessageIds.delete(messageId);
                    messageCard.style.background = messageCard.classList.contains('message-reply') ? 'var(--gray-100)' : 'var(--gray-50)';
                }
                
                updateBulkActionsUI();
            });
        });
        
        // Handle select all checkbox
        if (selectAllCheckbox) {
            selectAllCheckbox.addEventListener('change', function() {
                const isChecked = this.checked;
                
                messageCheckboxes().forEach(checkbox => {
                    checkbox.checked = isChecked;
                    const messageId = checkbox.getAttribute('data-message-id');
                    const messageCard = checkbox.closest('.message-row');
                    
                    if (isChecked) {
                        selectedMessageIds.add(messageId);
                        messageCard.style.background = 'var(--primary-light)';
                    } else {
                        selectedMessageIds.delete(messageId);
                        messageCard.style.background = messageCard.classList.contains('message-reply') ? 'var(--gray-100)' : 'var(--gray-50)';
                    }
                });
                
                updateBulkActionsUI();
            });
        }

        // Handle bulk approve button
        if (bulkApproveBtn) {
            bulkApproveBtn.addEventListener('click', function() {
                const count = selectedMessageIds.size;

                if (count === 0) return;

                const guestbookId = window.location.pathname.split('/')[3];
                const messageIds = Array.from(selectedMessageIds);

                setBulkButtonsDisabled(true);
                bulkApproveBtn.innerHTML = '<span class="spinner"></span> Approving...';

                fetch(`/admin/guestbook/${guestbookId}/messages/bulk-approve`, {
                    method: 'POST',
                    headers: {
                        'Content-Type': 'application/json',
                        'Accept': 'application/json',
                        'X-CSRF-Token': csrfToken,
                    },
                    body: JSON.stringify({ message_ids: messageIds })
                })
                .then(response => confirmMutation(response, 'Messages approved successfully'))
                .then(() => {
                    if (window.showToast) {
                        window.showToast(`Successfully approved ${count} message${count !== 1 ? 's' : ''}`, 'success');
                    }

                    setTimeout(() => {
                        window.location.reload();
                    }, 500);
                })
                .catch(error => {
                    console.error('Error:', error);
                    if (window.showToast) {
                        window.showToast(error.message, 'error');
                    }
                    setBulkButtonsDisabled(false);
                    bulkApproveBtn.innerHTML = 'Approve Selected';
                });
            });
        }

        // Handle bulk spam button
        if (bulkSpamBtn) {
            bulkSpamBtn.addEventListener('click', function() {
                const count = selectedMessageIds.size;

                if (count === 0) return;

                const modal = document.createElement('div');
                modal.style.cssText = `
                    position: fixed;
                    top: 0;
                    left: 0;
                    right: 0;
                    bottom: 0;
                    background: rgba(0, 0, 0, 0.5);
                    display: flex;
                    align-items: center;
                    justify-content: center;
                    z-index: 10000;
                    animation: fadeIn 0.2s ease;
                `;

                const dialog = document.createElement('div');
                dialog.style.cssText = `
                    background: white;
                    border-radius: var(--border-radius);
                    padding: 2rem;
                    max-width: 420px;
                    box-shadow: var(--shadow-lg);
                    animation: slideIn 0.3s ease;
                `;

                dialog.innerHTML = `
                    <h3 style="margin-top: 0; color: var(--warning-color);">🛡️ Mark Selected as Spam</h3>
                    <p style="color: var(--gray-700);">Mark <strong>${count} selected message${count !== 1 ? 's' : ''}</strong> as spam and delete them (including any replies)? This also trains the spam filter to catch similar messages.</p>
                    <div style="display: flex; gap: 1rem; justify-content: flex-end; margin-top: 1.5rem;">
                        <button class="btn btn-outline" id="cancel-bulk-spam">Cancel</button>
                        <button class="btn btn-warning" id="confirm-bulk-spam">Mark ${count} as Spam</button>
                    </div>
                `;

                modal.appendChild(dialog);
                document.body.appendChild(modal);

                document.getElementById('cancel-bulk-spam').onclick = () => modal.remove();

                document.getElementById('confirm-bulk-spam').onclick = () => {
                    modal.remove();

                    const guestbookId = window.location.pathname.split('/')[3];
                    const messageIds = Array.from(selectedMessageIds);

                    setBulkButtonsDisabled(true);
                    bulkSpamBtn.innerHTML = '<span class="spinner"></span> Marking Spam...';

                    fetch(`/admin/guestbook/${guestbookId}/messages/bulk-spam`, {
                        method: 'POST',
                        headers: {
                            'Content-Type': 'application/json',
                            'Accept': 'application/json',
                            'X-CSRF-Token': csrfToken,
                        },
                        body: JSON.stringify({ message_ids: messageIds })
                    })
                    .then(response => confirmMutation(response, 'Messages marked as spam'))
                    .then(() => {
                        messageIds.forEach(id => {
                            const messageCard = messagesContainer.querySelector(`.message-row[data-message-id="${id}"]`);
                            if (messageCard) {
                                messageCard.style.animation = 'fadeOut 0.3s ease';
                                messageCard.remove();
                            }
                        });

                        selectedMessageIds.clear();
                        updateBulkActionsUI();

                        if (window.showToast) {
                            window.showToast(`Marked ${count} message${count !== 1 ? 's' : ''} as spam and deleted them.`, 'success');
                        }

                        setTimeout(() => {
                            window.location.reload();
                        }, 1000);
                    })
                    .catch(error => {
                        console.error('Error:', error);
                        if (window.showToast) {
                            window.showToast(error.message, 'error');
                        }
                        setBulkButtonsDisabled(false);
                        bulkSpamBtn.innerHTML = 'Mark Spam';
                    });
                };

                modal.onclick = (e) => {
                    if (e.target === modal) modal.remove();
                };
            });
        }
        
        // Handle bulk delete button
        if (bulkDeleteBtn) {
            bulkDeleteBtn.addEventListener('click', function() {
                const count = selectedMessageIds.size;
                
                if (count === 0) return;
                
                // Create custom confirmation modal
                const modal = document.createElement('div');
                modal.style.cssText = `
                    position: fixed;
                    top: 0;
                    left: 0;
                    right: 0;
                    bottom: 0;
                    background: rgba(0, 0, 0, 0.5);
                    display: flex;
                    align-items: center;
                    justify-content: center;
                    z-index: 10000;
                    animation: fadeIn 0.2s ease;
                `;
                
                const dialog = document.createElement('div');
                dialog.style.cssText = `
                    background: white;
                    border-radius: var(--border-radius);
                    padding: 2rem;
                    max-width: 400px;
                    box-shadow: var(--shadow-lg);
                    animation: slideIn 0.3s ease;
                `;
                
                dialog.innerHTML = `
                    <h3 style="margin-top: 0; color: var(--error-color);">⚠️ Confirm Bulk Deletion</h3>
                    <p style="color: var(--gray-700);">Are you sure you want to delete <strong>${count} selected message${count !== 1 ? 's' : ''}</strong>? Deleting a parent also deletes all its replies. This action cannot be undone.</p>
                    <div style="display: flex; gap: 1rem; justify-content: flex-end; margin-top: 1.5rem;">
                        <button class="btn btn-outline" id="cancel-bulk-delete">Cancel</button>
                        <button class="btn btn-danger" id="confirm-bulk-delete">Delete ${count} Message${count !== 1 ? 's' : ''}</button>
                    </div>
                `;
                
                modal.appendChild(dialog);
                document.body.appendChild(modal);
                
                // Handle cancel
                document.getElementById('cancel-bulk-delete').onclick = () => modal.remove();
                
                // Handle confirm
                document.getElementById('confirm-bulk-delete').onclick = () => {
                    modal.remove();
                    
                    // Perform bulk delete
                    const guestbookId = window.location.pathname.split('/')[3];
                    const messageIds = Array.from(selectedMessageIds);
                    
                    // Show loading state
                    setBulkButtonsDisabled(true);
                    bulkDeleteBtn.innerHTML = '<span class="spinner"></span> Deleting...';
                    
                    fetch(`/admin/guestbook/${guestbookId}/messages/bulk-delete`, {
                        method: 'POST',
                        headers: {
                            'Content-Type': 'application/json',
                            'Accept': 'application/json',
                            'X-CSRF-Token': csrfToken,
                        },
                        body: JSON.stringify({ message_ids: messageIds })
                    })
                    .then(response => confirmMutation(response, 'Messages deleted successfully'))
                    .then(() => {
                            // Remove deleted messages from DOM
                            messageIds.forEach(id => {
                                const messageCard = messagesContainer.querySelector(`.message-row[data-message-id="${id}"]`);
                                if (messageCard) {
                                    messageCard.style.animation = 'fadeOut 0.3s ease';
                                    messageCard.remove();
                                }
                            });
                            
                            // Clear selection
                            selectedMessageIds.clear();
                            updateBulkActionsUI();
                            
                            // Show success message
                            if (window.showToast) {
                                window.showToast(`Deleted ${count} selected message${count !== 1 ? 's' : ''} and any replies to selected parents.`, 'success');
                            }
                            
                            // Reload page after animation
                            setTimeout(() => {
                                window.location.reload();
                            }, 1000);
                    })
                    .catch(error => {
                        console.error('Error:', error);
                        if (window.showToast) {
                            window.showToast(error.message, 'error');
                        }
                        setBulkButtonsDisabled(false);
                        bulkDeleteBtn.innerHTML = 'Delete Selected';
                    });
                };
                
                // Close on background click
                modal.onclick = (e) => {
                    if (e.target === modal) {
                        modal.remove();
                    }
                };
            });
        }
    }
    
    document.querySelectorAll('[data-character-limit], [data-byte-limit]').forEach(input => {
        function validateLength() {
            const value = input.value.trim();
            const limit = Number(input.dataset.characterLimit || input.dataset.byteLimit);
            const length = input.dataset.characterLimit ? Array.from(value).length : new TextEncoder().encode(value).length;
            input.setCustomValidity(length > limit ? `Use at most ${limit} ${input.dataset.characterLimit ? 'characters' : 'bytes'}.` : '');
        }
        input.addEventListener('input', validateLength);
        validateLength();
    });

    // Add fade-in animation to cards
    const cards = document.querySelectorAll('.card, .guestbook-card');
    cards.forEach((card, index) => {
        card.style.opacity = '0';
        card.style.transform = 'translateY(20px)';
        setTimeout(() => {
            card.style.transition = 'opacity 0.3s ease, transform 0.3s ease';
            card.style.opacity = '1';
            card.style.transform = 'translateY(0)';
        }, index * 50);
    });
    
    // Proof-of-Work verification on /admin/signup
    const signupPowBox = document.getElementById('signup-pow-container');
    if (signupPowBox) {
        const signupForm = signupPowBox.closest('form');
        const powCheckbox = document.getElementById('signup-pow-checkbox');
        const powStatus = document.getElementById('signup-pow-status');
        const powChallengeInput = document.getElementById('signup-pow-challenge');
        const powNonceInput = document.getElementById('signup-pow-nonce');
        const submitBtn = signupForm ? signupForm.querySelector('button[type="submit"], input[type="submit"]') : null;
        const powEndpoint = signupPowBox.getAttribute('data-pow-endpoint') || '/api/signup-pow-challenge';

        let powReady = false;
        let powWorker = null;
        let workerURL = null;
        let powRequest = null;
        let powTimer = null;
        let activeJob = 0;

        function unsupportedReason() {
            if (!window.isSecureContext) {
                return 'Verification requires HTTPS. Open this page over HTTPS to create an account.';
            }
            if (!window.crypto || !window.crypto.subtle || typeof Worker !== 'function' || !URL.createObjectURL) {
                return 'Verification requires Web Crypto and Web Workers. Use a current browser and reload.';
            }
            return '';
        }

        function updateSignupSubmit() {
            if (submitBtn) {
                submitBtn.disabled = !powReady;
            }
        }

        function clearPowWork() {
            if (powRequest) powRequest.abort();
            if (powWorker) powWorker.terminate();
            if (workerURL) URL.revokeObjectURL(workerURL);
            clearTimeout(powTimer);
            powRequest = null;
            powWorker = null;
            workerURL = null;
        }

        function failSignupPow(message) {
            clearPowWork();
            powReady = false;
            powChallengeInput.value = '';
            powNonceInput.value = '';
            powCheckbox.checked = false;
            powCheckbox.disabled = !!unsupportedReason();
            powStatus.textContent = message;
            powStatus.className = 'signup-pow-status signup-pow-status--error';
            updateSignupSubmit();
        }

        const workerCode = `
            self.onmessage = async function(event) {
                try {
                    const challenge = event.data.challenge;
                    const difficulty = event.data.difficulty;
                    const encoder = new TextEncoder();
                    const batchSize = 64;
                    for (let base = 0; ; base += batchSize) {
                        const values = new Array(batchSize);
                        const digests = new Array(batchSize);
                        for (let i = 0; i < batchSize; i++) {
                            const v = (base + i).toString(16);
                            values[i] = v;
                            digests[i] = crypto.subtle.digest("SHA-256", encoder.encode(challenge + v));
                        }
                        const results = await Promise.all(digests);
                        for (let i = 0; i < batchSize; i++) {
                            const hash = new Uint8Array(results[i]);
                            let valid = true;
                            for (let bit = 0; bit < difficulty; bit++) {
                                if (hash[Math.floor(bit / 8)] & (128 >> (bit % 8))) { valid = false; break; }
                            }
                            if (valid) { self.postMessage({ found: true, nonce: values[i] }); return; }
                        }
                    }
                } catch (error) { self.postMessage({ error: true }); }
            };
        `;

        const initialUnsupported = unsupportedReason();
        if (initialUnsupported) {
            powCheckbox.disabled = true;
            powStatus.textContent = initialUnsupported;
            powStatus.className = 'signup-pow-status signup-pow-status--error';
        } else {
            powStatus.className = 'signup-pow-status';
        }
        updateSignupSubmit();

        if (signupForm) {
            signupForm.addEventListener('submit', function(e) {
                if (!powReady || !powChallengeInput.value || !powNonceInput.value) {
                    e.preventDefault();
                    e.stopImmediatePropagation();
                    if (!powCheckbox.disabled) {
                        powStatus.textContent = 'Check the box to verify you are not a robot.';
                        powStatus.className = 'signup-pow-status signup-pow-status--error';
                    }
                }
            });
        }

        powCheckbox.addEventListener('change', async function() {
            if (!powCheckbox.checked) {
                clearPowWork();
                powReady = false;
                powChallengeInput.value = '';
                powNonceInput.value = '';
                powStatus.textContent = 'I\u2019m not a robot';
                powStatus.className = 'signup-pow-status';
                updateSignupSubmit();
                return;
            }
            const unsupported = unsupportedReason();
            if (unsupported) {
                failSignupPow(unsupported);
                return;
            }
            clearPowWork();
            const job = ++activeJob;
            powReady = false;
            updateSignupSubmit();
            powCheckbox.disabled = true;
            powStatus.textContent = 'Verifying\u2026';
            powStatus.className = 'signup-pow-status signup-pow-status--loading';
            powRequest = new AbortController();
            powTimer = setTimeout(function() {
                activeJob++;
                failSignupPow('Verification timed out. Check the box to try again.');
            }, 60000);

            try {
                const response = await fetch(powEndpoint, { signal: powRequest.signal });
                if (!response.ok || response.redirected) throw new Error('Challenge unavailable');
                const data = await response.json();
                if (!data || typeof data.challenge !== 'string' || !data.challenge ||
                    !Number.isInteger(data.difficulty) || data.difficulty < 1 || data.difficulty > 256) {
                    throw new Error('Invalid challenge');
                }
                if (job !== activeJob) return;
                workerURL = URL.createObjectURL(new Blob([workerCode], { type: 'application/javascript' }));
                powWorker = new Worker(workerURL);
                powWorker.onerror = powWorker.onmessageerror = function(event) {
                    if (event && event.preventDefault) event.preventDefault();
                    if (job === activeJob) failSignupPow('Verification worker failed. Check the box to retry.');
                };
                powWorker.onmessage = function(event) {
                    if (job !== activeJob) return;
                    if (event.data && event.data.found === true && typeof event.data.nonce === 'string' && /^[0-9a-f]+$/i.test(event.data.nonce)) {
                        powChallengeInput.value = data.challenge;
                        powNonceInput.value = event.data.nonce;
                        clearPowWork();
                        powReady = true;
                        powCheckbox.checked = true;
                        powCheckbox.disabled = true;
                        powStatus.textContent = 'Verified \u2713';
                        powStatus.className = 'signup-pow-status signup-pow-status--verified';
                        updateSignupSubmit();
                    } else {
                        failSignupPow('Verification worker failed. Check the box to try again.');
                    }
                };
                powWorker.postMessage({ challenge: data.challenge, difficulty: data.difficulty });
            } catch (err) {
                if (job === activeJob) {
                    failSignupPow('Verification failed. Check the box to try again.');
                }
            }
        });
    }

    // Enhance form submissions with loading state
    const forms = document.querySelectorAll('form');
    forms.forEach(form => {
        form.addEventListener('submit', function(e) {
            const submitBtn = form.querySelector('button[type="submit"], input[type="submit"]');
            if (submitBtn && !submitBtn.disabled) {
                const originalText = submitBtn.innerHTML || submitBtn.value;
                const isInput = submitBtn.tagName === 'INPUT';
                
                // Add loading spinner
                if (isInput) {
                    submitBtn.value = 'Loading...';
                } else {
                    submitBtn.innerHTML = '<span class="spinner"></span> Processing...';
                }
                submitBtn.disabled = true;
                
                // Re-enable after a timeout (in case of errors)
                setTimeout(() => {
                    submitBtn.disabled = false;
                    if (isInput) {
                        submitBtn.value = originalText;
                    } else {
                        submitBtn.innerHTML = originalText;
                    }
                }, 10000);
            }
        });
    });
    
    // Add copy to clipboard functionality for embed codes
    const copyButtons = document.querySelectorAll('.copy-btn');
    copyButtons.forEach(btn => {
        btn.addEventListener('click', function() {
            const targetId = btn.getAttribute('data-target');
            const targetElement = document.getElementById(targetId);
            
            if (targetElement) {
                const text = targetElement.textContent || targetElement.value;
                navigator.clipboard.writeText(text).then(() => {
                    const originalText = btn.textContent;
                    btn.textContent = '✓ Copied!';
                    btn.classList.add('btn-success');
                    
                    setTimeout(() => {
                        btn.textContent = originalText;
                        btn.classList.remove('btn-success');
                    }, 2000);
                }).catch(err => {
                    console.error('Failed to copy:', err);
                });
            }
        });
    });
    
    // Add confirmation dialogs with better styling
    const deleteButtons = document.querySelectorAll('button[onclick*="confirm"]');
    deleteButtons.forEach(btn => {
        btn.onclick = function(e) {
            e.preventDefault();
            
            // Create custom confirmation modal
            const modal = document.createElement('div');
            modal.style.cssText = `
                position: fixed;
                top: 0;
                left: 0;
                right: 0;
                bottom: 0;
                background: rgba(0, 0, 0, 0.5);
                display: flex;
                align-items: center;
                justify-content: center;
                z-index: 10000;
                animation: fadeIn 0.2s ease;
            `;
            
            const dialog = document.createElement('div');
            dialog.style.cssText = `
                background: white;
                border-radius: var(--border-radius);
                padding: 2rem;
                max-width: 400px;
                box-shadow: var(--shadow-lg);
                animation: slideIn 0.3s ease;
            `;
            
            const isSpamConfirm = btn.dataset.confirmKind === 'spam';
            const modalTitle = isSpamConfirm ? '🛡️ Mark as Spam' : '⚠️ Confirm Deletion';
            const modalBody = isSpamConfirm
                ? 'Mark this message as spam and delete it (including any replies)? It will also train your spam filter. This action cannot be undone.'
                : 'Are you sure you want to delete this? Deleting a guestbook or parent message also deletes its replies. This action cannot be undone.';
            const confirmLabel = isSpamConfirm ? 'Mark Spam' : 'Delete';

            dialog.innerHTML = `
                <h3 style="margin-top: 0; color: var(--error-color);">${modalTitle}</h3>
                <p style="color: var(--gray-700);">${modalBody}</p>
                <div style="display: flex; gap: 1rem; justify-content: flex-end; margin-top: 1.5rem;">
                    <button class="btn btn-outline" id="cancel-btn">Cancel</button>
                    <button class="btn btn-danger" id="confirm-btn">${confirmLabel}</button>
                </div>
            `;
            
            modal.appendChild(dialog);
            document.body.appendChild(modal);
            
            // Handle modal actions
            document.getElementById('cancel-btn').onclick = () => modal.remove();
            document.getElementById('confirm-btn').onclick = () => {
                modal.remove();
                // Submit the parent form
                const form = btn.closest('form');
                if (form) {
                    form.submit();
                }
            };
            
            // Close on background click
            modal.onclick = (e) => {
                if (e.target === modal) {
                    modal.remove();
                }
            };
            
            return false;
        };
    });
    
    // Auto-save indicator for forms
    const textareas = document.querySelectorAll('textarea[name="customPageCSS"]');
    textareas.forEach(textarea => {
        let saveTimeout;
        const indicator = document.createElement('div');
        indicator.className = 'text-small text-muted';
        indicator.style.marginTop = '0.5rem';
        textarea.parentNode.appendChild(indicator);
        
        textarea.addEventListener('input', function() {
            indicator.textContent = 'Typing...';
            clearTimeout(saveTimeout);
            
            saveTimeout = setTimeout(() => {
                indicator.innerHTML = '<span style="color: var(--success-color);">✓ Ready to save</span>';
            }, 1000);
        });
    });
    
    // Enhance navigation with active state
    const currentPath = window.location.pathname;
    const navLinks = document.querySelectorAll('.nav a');
    navLinks.forEach(link => {
        if (link.getAttribute('href') === currentPath) {
            link.classList.add('active');
            link.style.background = 'var(--primary-light)';
            link.style.color = 'var(--primary-color)';
        }
    });
    
    // Add smooth scroll behavior
    document.querySelectorAll('a[href^="#"]').forEach(anchor => {
        anchor.addEventListener('click', function(e) {
            e.preventDefault();
            const target = document.querySelector(this.getAttribute('href'));
            if (target) {
                target.scrollIntoView({
                    behavior: 'smooth',
                    block: 'start'
                });
            }
        });
    });
    
    // Password strength indicator
    const passwordInputs = document.querySelectorAll('input[type="password"][name*="new"]');
    passwordInputs.forEach(input => {
        const strengthIndicator = document.createElement('div');
        strengthIndicator.className = 'form-hint';
        strengthIndicator.style.marginTop = '0.25rem';
        input.parentNode.appendChild(strengthIndicator);
        
        input.addEventListener('input', function() {
            const password = input.value;
            let strength = 0;
            
            if (password.length >= 8) strength++;
            if (password.length >= 12) strength++;
            if (/[a-z]/.test(password) && /[A-Z]/.test(password)) strength++;
            if (/\d/.test(password)) strength++;
            if (/[^a-zA-Z\d]/.test(password)) strength++;
            
            const strengthLevels = ['Very Weak', 'Weak', 'Fair', 'Good', 'Strong'];
            const strengthColors = ['var(--error-color)', 'var(--warning-color)', '#F59E0B', '#10B981', 'var(--success-color)'];
            strength = Math.min(strength, strengthLevels.length - 1);
            
            if (password.length > 0) {
                strengthIndicator.innerHTML = `
                    <span style="color: ${strengthColors[strength]}">
                        Password strength: ${strengthLevels[strength]}
                    </span>
                `;
            } else {
                strengthIndicator.innerHTML = '';
            }
        });
    });
});

// Add CSS animation keyframes dynamically
const style = document.createElement('style');
style.textContent = `
    @keyframes slideIn {
        from {
            transform: translateY(-20px);
            opacity: 0;
        }
        to {
            transform: translateY(0);
            opacity: 1;
        }
    }
    @keyframes fadeOut {
        from {
            opacity: 1;
        }
        to {
            opacity: 0;
        }
    }
`;
document.head.appendChild(style);

// Toast notification system
window.showToast = function(message, type = 'info') {
    const toast = document.createElement('div');
    toast.className = `callout callout-${type}`;
    toast.style.cssText = `
        position: fixed;
        top: 80px;
        right: 20px;
        z-index: 10000;
        max-width: 400px;
        animation: slideIn 0.3s ease;
        cursor: pointer;
    `;
    toast.setAttribute('role', type === 'error' ? 'alert' : 'status');
    const text = document.createElement('p');
    text.style.margin = '0';
    text.textContent = message;
    toast.appendChild(text);
    
    document.body.appendChild(toast);
    
    // Auto-remove after 5 seconds
    setTimeout(() => {
        toast.style.animation = 'fadeOut 0.3s ease';
        setTimeout(() => toast.remove(), 300);
    }, 5000);
    
    // Click to dismiss
    toast.onclick = () => {
        toast.style.animation = 'fadeOut 0.3s ease';
        setTimeout(() => toast.remove(), 300);
    };
};
